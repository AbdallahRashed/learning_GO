package supervisor

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// needUserNamespaces skips the test where unprivileged user namespaces
// are disabled (some distributions, many CI containers).
func needUserNamespaces(t *testing.T) {
	t.Helper()
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
	if err := cmd.Run(); err != nil {
		t.Skipf("unprivileged user namespaces unavailable: %v", err)
	}
}

func isolated(name string, script string) Program {
	return Program{Name: name, Isolate: true, Restart: RestartNever, Command: []string{"sh", "-c", script}}
}

func TestIsolatedProgramHasItsOwnWorld(t *testing.T) {
	needUserNamespaces(t)
	script := `echo "uid=$(id -u) host=$(hostname)"
echo "init=$(tr '\0' ' ' </proc/1/cmdline)"
echo "sh=$$"
echo "procs=$(ls /proc | grep -c '^[0-9]')"`
	p := isolated("box", script)
	p.Hostname = "box1"
	rec, out := run(t, 10*time.Second, p)
	// uid 0: root, but only inside the user namespace. The hostname is
	// the container's own.
	if !strings.Contains(out, "[box] uid=0 host=box1\n") {
		t.Errorf("output:\n%s", out)
	}
	// PID 1 in here is our init: a copy of this binary.
	if !strings.Contains(out, initArg) {
		t.Errorf("PID 1 is not the supervisor's init:\n%s", out)
	}
	// The shell is a small PID, but not 2: init's Go runtime threads took
	// the first numbers (threads draw from the same PID space). Measured: 9.
	var shPID, procs int
	for _, line := range strings.Split(out, "\n") {
		fmt.Sscanf(line, "[box] sh=%d", &shPID)
		fmt.Sscanf(line, "[box] procs=%d", &procs)
	}
	if shPID <= 1 || shPID > 64 {
		t.Errorf("sh has PID %d", shPID)
	}
	// The fresh /proc lists only this namespace (init, sh, the $(...)
	// subshell, ls, grep), not the host's hundreds of processes.
	if procs < 3 || procs > 8 {
		t.Errorf("%d processes visible", procs)
	}
	t.Logf("sh is PID %d; %d processes visible", shPID, procs)
	if ex := rec.exits(); len(ex) != 1 || !ex[0].Success() {
		t.Errorf("exits %v", ex)
	}
}

func TestIsolatedExitCodeIsPassedThrough(t *testing.T) {
	needUserNamespaces(t)
	rec, _ := run(t, 10*time.Second, isolated("seven", "exit 7"))
	if ex := rec.exits(); len(ex) != 1 || ex[0].Code != 7 {
		t.Errorf("exits %v, want code 7", ex)
	}
}

// Orphans are re-parented to PID 1, which must reap them, or they stay
// zombies (state Z) forever.
func TestIsolatedInitReapsOrphans(t *testing.T) {
	needUserNamespaces(t)
	// The inner sh starts `sleep` in the background and exits at once, so
	// sleep's parent becomes init. When sleep exits, only init can reap it.
	script := `sh -c 'sleep 0.1 &'; sleep 0.5; echo "zombies=$(grep -l '^State:.*Z' /proc/[0-9]*/status 2>/dev/null | wc -l)"`
	_, out := run(t, 10*time.Second, isolated("orphans", script))
	if !strings.Contains(out, "[orphans] zombies=0\n") {
		t.Errorf("output:\n%s", out)
	}
}

// The supervisor signals init (the main process). Init must forward the
// signal: the program gets it and can react.
func TestIsolatedInitForwardsSignals(t *testing.T) {
	needUserNamespaces(t)
	st := start(t, isolated("reload", `trap 'echo reloading' HUP; echo ready; while :; do sleep 0.05; done`))
	st.waitOutput(t, "[reload] ready")
	st.s.Signal(syscall.SIGHUP)
	st.waitOutput(t, "[reload] reloading")
}

// A graceful stop works through init too, and the program's clean exit
// becomes the container's exit status.
func TestIsolatedGracefulStop(t *testing.T) {
	needUserNamespaces(t)
	st := start(t, isolated("polite", `trap 'echo cleaning up; exit 0' TERM; echo ready; while :; do sleep 0.05; done`))
	st.waitOutput(t, "[polite] ready")
	if d := st.stop(t); d > 3*time.Second {
		t.Errorf("stop took %v", d)
	}
	if !strings.Contains(st.out.String(), "[polite] cleaning up") {
		t.Errorf("output:\n%s", st.out.String())
	}
	if ex := st.rec.exits(); len(ex) != 1 || !ex[0].Success() {
		t.Errorf("exits %v", ex)
	}
}
