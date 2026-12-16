package supervisor

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var quiet = slog.New(slog.DiscardHandler)

// recorder collects events from the supervisor's goroutines.
type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) record(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) kinds() []EventKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ks []EventKind
	for _, e := range r.events {
		ks = append(ks, e.Kind)
	}
	return ks
}

func (r *recorder) exits() []ExitStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	var st []ExitStatus
	for _, e := range r.events {
		if e.Kind == Exited {
			st = append(st, e.Status)
		}
	}
	return st
}

// syncBuffer is a bytes.Buffer safe to write from several goroutines
// (the supervisor already serialises lines; this protects the reads).
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func run(t *testing.T, timeout time.Duration, programs ...Program) (*recorder, string) {
	t.Helper()
	rec := &recorder{}
	out := &syncBuffer{}
	s := &Supervisor{Programs: programs, Output: out, Logger: quiet, OnEvent: rec.record}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	return rec, out.String()
}

func TestOutputIsPrefixedAndCompleted(t *testing.T) {
	rec, out := run(t, 10*time.Second, Program{
		Name: "hello", Restart: RestartNever,
		Command: helper("print", "line one", "stderr", "to stderr", "print", "line two"),
	})
	for _, want := range []string{"[hello] line one\n", "[hello] to stderr\n", "[hello] line two\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	if got := rec.kinds(); len(got) != 2 || got[0] != Started || got[1] != Exited {
		t.Errorf("events %v", got)
	}
	if st := rec.exits()[0]; !st.Success() {
		t.Errorf("status %v", st)
	}
}

// A child that prints a burst and exits immediately: every line must
// arrive, which only works if the pipes are drained before cmd.Wait.
func TestLargeOutputIsComplete(t *testing.T) {
	const n = 20000
	_, out := run(t, 10*time.Second, Program{Name: "burst", Restart: RestartNever, Command: helper("print-many", "20000")})
	if got := strings.Count(out, "\n"); got != n || !strings.Contains(out, "[burst] line 19999\n") {
		t.Fatalf("got %d of %d lines", got, n)
	}
}

func TestRestartPolicies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   RestartPolicy
		exitCode string
		wantRuns int
	}{
		{"on-failure restarts a failing program", RestartOnFailure, "3", 3},
		{"on-failure leaves a successful one alone", RestartOnFailure, "0", 1},
		{"always restarts even on success", RestartAlways, "0", 3},
		{"never means never", RestartNever, "3", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // these mostly wait: run them at the same time
			rec, _ := run(t, 10*time.Second, Program{
				Name: "p", Restart: tc.policy, MaxRestarts: 2,
				BackoffMin: Duration(time.Millisecond),
				Command:    helper("exit", tc.exitCode),
			})
			if runs := len(rec.exits()); runs != tc.wantRuns {
				t.Errorf("ran %d times, want %d (events %v)", runs, tc.wantRuns, rec.kinds())
			}
		})
	}
}

func TestGivesUpAfterMaxRestarts(t *testing.T) {
	rec, _ := run(t, 10*time.Second, Program{
		Name: "flaky", MaxRestarts: 3, BackoffMin: Duration(time.Millisecond),
		Command: helper("exit", "1"),
	})
	ks := rec.kinds()
	if ks[len(ks)-1] != GaveUp || len(rec.exits()) != 4 {
		t.Errorf("events %v", ks)
	}
}

func TestBackoffDoubles(t *testing.T) {
	rec, _ := run(t, 10*time.Second, Program{
		Name: "flaky", MaxRestarts: 4,
		BackoffMin: Duration(10 * time.Millisecond), BackoffMax: Duration(time.Second),
		Command: helper("exit", "1"),
	})
	var delays []time.Duration
	for _, e := range rec.events {
		if e.Kind == Restarting {
			delays = append(delays, e.Delay)
		}
	}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	if len(delays) != len(want) {
		t.Fatalf("delays %v", delays)
	}
	for i := range want {
		if delays[i] != want[i] {
			t.Errorf("delays %v, want %v", delays, want)
			break
		}
	}
}

func TestExitStatuses(t *testing.T) {
	rec, _ := run(t, 10*time.Second,
		Program{Name: "code", Restart: RestartNever, Command: helper("exit", "42")},
		Program{Name: "signal", Restart: RestartNever, Command: helper("kill-self")},
		Program{Name: "missing", Restart: RestartNever, Command: []string{"/no/such/binary"}},
	)
	byName := map[string]ExitStatus{}
	rec.mu.Lock()
	for _, e := range rec.events {
		if e.Kind == Exited {
			byName[e.Program] = e.Status
		}
	}
	rec.mu.Unlock()
	if st := byName["code"]; st.Code != 42 || st.String() != "exit code 42" {
		t.Errorf("code: %+v", st)
	}
	if st := byName["signal"]; st.Signal != syscall.SIGKILL || st.String() != "killed by signal 9 (killed)" {
		t.Errorf("signal: %+v %q", st, st.String())
	}
	if st := byName["missing"]; st.Err == nil || !strings.Contains(st.String(), "no such file") {
		t.Errorf("missing: %+v", st)
	}
}

func TestCancelStopsEverything(t *testing.T) {
	start := time.Now()
	rec, _ := run(t, 300*time.Millisecond,
		Program{Name: "a", Command: helper("sleep", "1h")},
		Program{Name: "b", Restart: RestartAlways, Command: helper("sleep", "1h")},
	)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Run took %v after cancel", d)
	}
	for _, st := range rec.exits() {
		if st.Signal != syscall.SIGTERM { // 4a: SIGKILL from CommandContext; 4b: a graceful SIGTERM
			t.Errorf("child ended with %v, want SIGTERM", st)
		}
	}
	for _, k := range rec.kinds() {
		if k == Restarting {
			t.Error("restarted a program during shutdown")
		}
	}
}

func TestInvalidPrograms(t *testing.T) {
	s := &Supervisor{Logger: quiet}
	if s.Run(context.Background()) == nil {
		t.Error("no programs: want an error")
	}
	s.Programs = []Program{{Name: "x"}}
	if s.Run(context.Background()) == nil {
		t.Error("no command: want an error")
	}
}
