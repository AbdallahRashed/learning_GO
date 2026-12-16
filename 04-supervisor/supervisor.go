// Package supervisor runs a set of programs, restarts them when they
// exit, and multiplexes their output: a small supervisord/systemd.
//
//	Supervisor.Run(ctx)
//	  ├─ go manage(program 1) ── loop: start ─► wait ─► decide ─► backoff ─► start ...
//	  ├─ go manage(program 2)
//	  └─ ...
//	each running child: stdout/stderr pipes ─► goroutine per pipe ─► "[name] line" ─► Output
package supervisor

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// RestartPolicy says when a program that exited is started again.
type RestartPolicy string

const (
	RestartNever     RestartPolicy = "never"
	RestartOnFailure RestartPolicy = "on-failure" // non-zero exit, killed by a signal, or failed to start
	RestartAlways    RestartPolicy = "always"
)

// Program describes one supervised process.
type Program struct {
	Name    string        `json:"name"`
	Command []string      `json:"command"` // argv; Command[0] is looked up in $PATH
	Restart RestartPolicy `json:"restart"` // default on-failure
	// MaxRestarts gives up after this many restarts; 0 means never give up.
	MaxRestarts int `json:"max_restarts"`
	// Backoff between restarts doubles from BackoffMin up to BackoffMax.
	// It resets once the program has stayed up for BackoffMax.
	BackoffMin Duration `json:"backoff_min"` // default 100ms
	BackoffMax Duration `json:"backoff_max"` // default 10s
}

// ExitStatus describes how one run of a program ended.
type ExitStatus struct {
	Code   int            // exit code; -1 if killed by a signal or never started
	Signal syscall.Signal // the signal that killed it, or 0
	Err    error          // set if the program could not be started at all
}

func (e ExitStatus) Success() bool { return e.Code == 0 && e.Err == nil }

func (e ExitStatus) String() string {
	switch {
	case e.Err != nil:
		return "failed to start: " + e.Err.Error()
	case e.Signal != 0:
		// Signal.String() is the libc description ("killed", "terminated"),
		// so print the number too.
		return fmt.Sprintf("killed by signal %d (%s)", int(e.Signal), e.Signal)
	default:
		return fmt.Sprintf("exit code %d", e.Code)
	}
}

// EventKind is what happened to a program.
type EventKind int

const (
	Started EventKind = iota // iota: 0, 1, 2, ... Go's enum idiom
	Exited
	Restarting
	GaveUp
)

func (k EventKind) String() string {
	return [...]string{"started", "exited", "restarting", "gave up"}[k]
}

// Event is reported to Supervisor.OnEvent (for tests, metrics, UIs).
type Event struct {
	Program string
	Kind    EventKind
	PID     int           // Started
	Status  ExitStatus    // Exited
	Delay   time.Duration // Restarting
}

// Supervisor runs Programs until its context is cancelled.
type Supervisor struct {
	Programs []Program
	// Output receives every line the children print, as "[name] line".
	// Lines from different children never interleave mid-line.
	Output  io.Writer
	Logger  *slog.Logger
	OnEvent func(Event) // optional; called from the managing goroutines

	outMu sync.Mutex // serialises writes to Output
}

// Run starts every program and supervises them until ctx is cancelled
// or every program has stopped for good. It returns once all of them
// have exited.
func (s *Supervisor) Run(ctx context.Context) error {
	if len(s.Programs) == 0 {
		return errors.New("supervisor: no programs")
	}
	for _, p := range s.Programs {
		if p.Name == "" || len(p.Command) == 0 {
			return fmt.Errorf("supervisor: program %q needs a name and a command", p.Name)
		}
	}
	var wg sync.WaitGroup
	for _, p := range s.Programs {
		wg.Go(func() { s.manage(ctx, p) })
	}
	wg.Wait()
	return nil
}

// manage runs one program over and over, according to its policy.
func (s *Supervisor) manage(ctx context.Context, p Program) {
	minDelay := cmp.Or(time.Duration(p.BackoffMin), 100*time.Millisecond)
	maxDelay := cmp.Or(time.Duration(p.BackoffMax), 10*time.Second)
	delay := minDelay
	for restarts := 0; ; restarts++ {
		started := time.Now()
		status := s.runOnce(ctx, p)
		if ctx.Err() != nil {
			return // we're shutting down: not a failure to react to
		}
		if !shouldRestart(cmp.Or(p.Restart, RestartOnFailure), status) {
			return
		}
		if p.MaxRestarts > 0 && restarts >= p.MaxRestarts {
			s.event(Event{Program: p.Name, Kind: GaveUp, Status: status})
			s.logger().Error("giving up", "program", p.Name, "restarts", restarts, "last", status.String())
			return
		}
		if time.Since(started) >= maxDelay {
			delay = minDelay // it ran fine for a while: this is a new problem, start over
		}
		s.event(Event{Program: p.Name, Kind: Restarting, Delay: delay})
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = min(2*delay, maxDelay)
	}
}

func shouldRestart(policy RestartPolicy, st ExitStatus) bool {
	switch policy {
	case RestartAlways:
		return true
	case RestartOnFailure:
		return !st.Success()
	default:
		return false
	}
}

// runOnce starts the program, streams its output, and waits for it.
func (s *Supervisor) runOnce(ctx context.Context, p Program) ExitStatus {
	// CommandContext kills the child (SIGKILL) when ctx is cancelled.
	// Step 4b replaces that with a graceful SIGTERM first.
	cmd := exec.CommandContext(ctx, p.Command[0], p.Command[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	if err := cmd.Start(); err != nil { // fork + exec; e.g. "executable file not found in $PATH"
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	s.event(Event{Program: p.Name, Kind: Started, PID: cmd.Process.Pid})
	s.logger().Info("started", "program", p.Name, "pid", cmd.Process.Pid)

	// Read both pipes until EOF *before* calling Wait: Wait closes the
	// pipes, and unread output would be lost (os/exec documents this).
	var readers sync.WaitGroup
	readers.Go(func() { s.copyLines(p.Name, stdout) })
	readers.Go(func() { s.copyLines(p.Name, stderr) })
	readers.Wait()

	return s.exited(p, statusOf(cmd.Wait()))
}

func (s *Supervisor) exited(p Program, st ExitStatus) ExitStatus {
	s.event(Event{Program: p.Name, Kind: Exited, Status: st})
	s.logger().Info("exited", "program", p.Name, "status", st.String())
	return st
}

// statusOf turns cmd.Wait's error into an ExitStatus.
func statusOf(err error) ExitStatus {
	if err == nil {
		return ExitStatus{}
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ExitStatus{Code: -1, Err: err} // e.g. an I/O error on the pipes
	}
	// ProcessState.Sys() is platform-specific; on Unix it's the raw wait
	// status from waitpid(2), which knows about signals.
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return ExitStatus{Code: -1, Signal: ws.Signal()}
	}
	return ExitStatus{Code: exitErr.ExitCode()}
}

// copyLines prefixes each line from r with the program name.
func (s *Supervisor) copyLines(name string, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20) // allow lines up to 1 MiB
	for sc.Scan() {
		if s.Output == nil {
			continue // still drain the pipe, or the child blocks when it fills
		}
		s.outMu.Lock()
		fmt.Fprintf(s.Output, "[%s] %s\n", name, sc.Bytes())
		s.outMu.Unlock()
	}
}

func (s *Supervisor) event(e Event) {
	if s.OnEvent != nil {
		s.OnEvent(e)
	}
}

func (s *Supervisor) logger() *slog.Logger {
	return cmp.Or(s.Logger, slog.Default())
}
