package supervisor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// started runs a supervisor in the background and returns a way to wait
// for output and to stop it.
type started struct {
	s      *Supervisor
	out    *syncBuffer
	rec    *recorder
	cancel context.CancelFunc
	done   chan struct{}
}

func start(t *testing.T, programs ...Program) *started {
	t.Helper()
	st := &started{out: &syncBuffer{}, rec: &recorder{}, done: make(chan struct{})}
	st.s = &Supervisor{Programs: programs, Output: st.out, Logger: quiet, OnEvent: st.rec.record}
	ctx, cancel := context.WithCancel(context.Background())
	st.cancel = cancel
	go func() { st.s.Run(ctx); close(st.done) }()
	t.Cleanup(func() { cancel(); <-st.done })
	return st
}

// waitOutput waits until the output contains want.
func (st *started) waitOutput(t *testing.T, want string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(st.out.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never contained %q:\n%s", want, st.out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	return st.out.String()
}

// stop cancels and returns how long Run took to return.
func (st *started) stop(t *testing.T) time.Duration {
	t.Helper()
	begin := time.Now()
	st.cancel()
	select {
	case <-st.done:
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return")
	}
	return time.Since(begin)
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !processGone(pid); {
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func scanInt(t *testing.T, out, prefix string) int {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if _, rest, ok := strings.Cut(sc.Text(), prefix); ok {
			var n int
			fmt.Sscan(rest, &n)
			return n
		}
	}
	t.Fatalf("no %q in output:\n%s", prefix, out)
	return 0
}

func TestGracefulStop(t *testing.T) {
	st := start(t, Program{Name: "polite", Command: helper("on-term-exit", "print", "ready", "sleep", "1h")})
	st.waitOutput(t, "[polite] ready")
	if d := st.stop(t); d > 2*time.Second {
		t.Errorf("stop took %v", d)
	}
	if !strings.Contains(st.out.String(), "[polite] got SIGTERM, cleaning up") {
		t.Errorf("child never saw SIGTERM:\n%s", st.out.String())
	}
	if ex := st.rec.exits(); len(ex) != 1 || !ex[0].Success() {
		t.Errorf("exits %v, want one clean exit", ex)
	}
}

func TestStubbornProgramIsKilledAfterTimeout(t *testing.T) {
	st := start(t, Program{
		Name: "stubborn", StopTimeout: Duration(300 * time.Millisecond),
		Command: helper("ignore-term", "print", "ready", "sleep", "1h"),
	})
	st.waitOutput(t, "[stubborn] ready")
	d := st.stop(t)
	if d < 300*time.Millisecond || d > 3*time.Second {
		t.Errorf("stop took %v, want ~300ms (the StopTimeout)", d)
	}
	if ex := st.rec.exits(); len(ex) != 1 || ex[0].Signal != syscall.SIGKILL {
		t.Errorf("exits %v, want SIGKILL", ex)
	}
}

// Stopping a program also stops what it started, because both are in
// the same process group.
func TestGrandchildrenAreStoppedToo(t *testing.T) {
	st := start(t, Program{Name: "parent", Command: helper("spawn-sleeper", "print", "ready", "sleep", "1h")})
	out := st.waitOutput(t, "[parent] ready")
	grandchild := scanInt(t, out, "grandchild ")
	st.stop(t)
	waitGone(t, grandchild)
}

// A program that starts a background job and exits: the job holds our
// pipes, so without cleanup the supervisor would wait for it forever.
func TestLeftoversOfAnExitedProgramAreStopped(t *testing.T) {
	st := start(t, Program{
		Name: "leaky", Restart: RestartNever, StopTimeout: Duration(time.Second),
		Command: helper("spawn-sleeper", "exit", "0"),
	})
	out := st.waitOutput(t, "[leaky] grandchild ")
	grandchild := scanInt(t, out, "grandchild ")
	select {
	case <-st.done: // Run returned on its own: the program is finished, leftovers and all
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor still waiting for the background job")
	}
	waitGone(t, grandchild)
}

func TestSignalIsForwardedToEveryProgram(t *testing.T) {
	st := start(t,
		Program{Name: "a", Command: helper("on-hup-print", "print", "ready", "sleep", "1h")},
		Program{Name: "b", Command: helper("on-hup-print", "print", "ready", "sleep", "1h")},
	)
	st.waitOutput(t, "[a] ready")
	st.waitOutput(t, "[b] ready")
	st.s.Signal(syscall.SIGHUP)
	st.waitOutput(t, "[a] got SIGHUP")
	st.waitOutput(t, "[b] got SIGHUP")
}

// Pdeathsig: when the supervisor itself is SIGKILLed (no chance to clean
// up), the kernel kills its children. The test starts a supervisor in a
// child process, kills it, and checks its program died too.
func TestChildrenDieWithTheSupervisor(t *testing.T) {
	argv := helper("supervise", "pid", "print", "ready", "sleep", "1h")
	sup := exec.Command(argv[0], argv[1:]...)
	out := &syncBuffer{}
	sup.Stdout = out
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	st := &started{out: out}
	st.waitOutput(t, "[inner] ready")
	inner := scanInt(t, out.String(), "[inner] pid ")

	sup.Process.Kill() // SIGKILL: the supervisor can't run any cleanup code
	sup.Wait()
	waitGone(t, inner)
}
