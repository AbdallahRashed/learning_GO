// Package supervisor runs a set of programs, restarts them when they
// exit, and multiplexes their output: a small supervisord/systemd.
//
//	Supervisor.Run(ctx)
//	  ├─ go manage(program 1) ── loop: start ─► wait ─► decide ─► backoff ─► start ...
//	  ├─ go manage(program 2)
//	  └─ ...
//	each running child: stdout/stderr pipes ─► goroutine per pipe ─► "[name] line" ─► Output
//
// Each program runs in its own process group, so stopping it also stops
// everything it started: SIGTERM to the group, then SIGKILL after
// StopTimeout.
package supervisor

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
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
	// StopTimeout is how long a program gets to exit after SIGTERM before
	// it (and its process group) is sent SIGKILL. Default 5s.
	StopTimeout Duration `json:"stop_timeout"`
	// Isolate runs the program in new user, PID, mount, UTS and IPC
	// namespaces: a minimal container (see isolate.go). The binary must
	// call MaybeRunInit at the start of main.
	Isolate  bool   `json:"isolate"`
	Hostname string `json:"hostname"` // inside the container; default Name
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

	outMu   sync.Mutex // serialises writes to Output
	mu      sync.Mutex
	running map[string]int // program name -> process group ID, while running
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

// runOnce starts the program in its own process group, streams its
// output, and waits for it.
//
//	ctx cancelled ──► SIGTERM to the group ── StopTimeout ──► SIGKILL to the group
//	main process exits by itself ──► leftovers in its group get the same treatment
func (s *Supervisor) runOnce(ctx context.Context, p Program) ExitStatus {
	timeout := cmp.Or(time.Duration(p.StopTimeout), 5*time.Second)
	cmd := exec.Command(p.Command[0], p.Command[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// A new process group whose ID is the child's PID: kill(-pgid, sig)
		// then reaches the child and everything it starts, unless one of
		// them deliberately creates its own group (daemons do).
		Setpgid: true,
		// Linux: if the supervisor dies (even by SIGKILL), the kernel sends
		// SIGKILL to the child. No orphans when the supervisor crashes.
		Pdeathsig: syscall.SIGKILL,
	}
	if p.Isolate {
		var err error
		if cmd, err = s.isolatedCommand(p); err != nil {
			return s.exited(p, ExitStatus{Code: -1, Err: err})
		}
	}

	// Our own pipes rather than cmd.StdoutPipe(): we keep the read ends,
	// so cmd.Wait can run concurrently with reading (StdoutPipe's ends
	// are closed by Wait, see step 4a).
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW // *os.File: passed to the child as fds 1 and 2
	err = cmd.Start()
	// The child has its own copies of the write ends now. Ours must be
	// closed, or the readers would never see EOF.
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		stdoutR.Close()
		stderrR.Close()
		return s.exited(p, ExitStatus{Code: -1, Err: err})
	}
	pgid := cmd.Process.Pid
	s.setRunning(p.Name, pgid)
	defer s.setRunning(p.Name, 0)
	s.event(Event{Program: p.Name, Kind: Started, PID: pgid})
	s.logger().Info("started", "program", p.Name, "pid", pgid)

	// Readers finish when every process holding the write ends (the child
	// and anything it started that inherited them) has exited.
	var readers sync.WaitGroup
	readers.Go(func() { s.copyLines(p.Name, stdoutR); stdoutR.Close() })
	readers.Go(func() { s.copyLines(p.Name, stderrR); stderrR.Close() })
	pipesClosed := make(chan struct{})
	go func() { readers.Wait(); close(pipesClosed) }()

	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()

	select {
	case <-exited: // the main process ended by itself
	case <-ctx.Done(): // shutdown
		s.stopGroup(p.Name, pgid, timeout, exited)
		<-exited
	}
	// The main process is gone. Anything left in its group (a background
	// job holding our pipes, say) would keep the readers blocked forever
	// and become an orphan: stop it too, like systemd's KillMode=control-group.
	if groupAlive(pgid) {
		s.logger().Warn("stopping leftover processes", "program", p.Name, "pgid", pgid)
		s.stopGroup(p.Name, pgid, timeout, pipesClosed)
	}
	<-pipesClosed
	return s.exited(p, statusOf(waitErr))
}

// stopGroup sends SIGTERM to the process group, and SIGKILL if done isn't
// closed within timeout.
//
// About PID reuse: the group ID is the leader's PID, and Linux never
// hands out a PID that is still in use as a process group ID, so while
// any member is alive the signal can't hit an unrelated process.
func (s *Supervisor) stopGroup(name string, pgid int, timeout time.Duration, done <-chan struct{}) {
	syscall.Kill(-pgid, syscall.SIGTERM) // negative PID: the whole group
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.logger().Warn("did not stop in time, sending SIGKILL", "program", name, "timeout", timeout)
		syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

// groupAlive reports whether any process is left in the group. Signal 0
// checks for existence and permission without sending anything.
func groupAlive(pgid int) bool {
	return syscall.Kill(-pgid, 0) == nil
}

// Signal sends sig to the main process of every running program (for
// example SIGHUP, which many daemons take as "reload your config").
//
// Only the main process, not its group: the first version signalled the
// group, and a forwarded SIGHUP killed every helper process that had no
// handler for it (shells' `sleep` children, say). The main process decides
// what to pass on, the same choice as systemd's ExecReload. Stopping is
// different: that must reach the whole group (stopGroup).
func (s *Supervisor) Signal(sig syscall.Signal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, pid := range s.running { // the group ID is the main process's PID
		if err := syscall.Kill(pid, sig); err != nil {
			s.logger().Warn("signal failed", "program", name, "signal", sig, "err", err)
		}
	}
}

func (s *Supervisor) setRunning(name string, pgid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == nil {
		s.running = make(map[string]int)
	}
	if pgid == 0 {
		delete(s.running, name)
	} else {
		s.running[name] = pgid
	}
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
