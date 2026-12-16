package supervisor

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// The helper-process pattern (used by os/exec's own tests): the test
// binary re-runs itself as the child, with an environment variable that
// turns it into a tiny scriptable program. No external binaries needed,
// and it behaves the same on every machine.
//
//	helper("print", "hello", "exit", "3") → prints hello, exits with 3
func helper(script ...string) []string {
	return append([]string{os.Args[0], "-test.run=^TestHelperProcess$", "--"}, script...)
}

// TestMain runs before any test. Setting the variable here makes every
// child we start (which inherits our environment) act as the helper.
func TestMain(m *testing.M) {
	os.Setenv("SUPERVISOR_HELPER", "1")
	// Under -race, a binary exiting with status 0 sleeps 1 s so that other
	// goroutines can still report races. Our children are copies of this
	// (race-enabled) test binary, so every successful child took a second
	// longer than needed: 5.6 s for the suite instead of ~1 s.
	os.Setenv("GORACE", "atexit_sleep_ms=0")
	os.Exit(m.Run())
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("SUPERVISOR_HELPER") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return // no "--": this is the real test run, not a child
	}
	args = args[1:]
	for len(args) > 0 {
		op := args[0]
		args = args[1:]
		arg := func() string { a := args[0]; args = args[1:]; return a }
		switch op {
		case "print":
			fmt.Println(arg())
		case "print-many": // N numbered lines, as fast as possible
			n, _ := strconv.Atoi(arg())
			w := bufio.NewWriter(os.Stdout)
			for i := range n {
				fmt.Fprintf(w, "line %d\n", i)
			}
			w.Flush()
		case "stderr":
			fmt.Fprintln(os.Stderr, arg())
		case "sleep":
			d, _ := time.ParseDuration(arg())
			time.Sleep(d)
		case "exit":
			code, _ := strconv.Atoi(arg())
			os.Exit(code)
		case "kill-self":
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(time.Second)
		default:
			fmt.Fprintln(os.Stderr, "helper: unknown op", op)
			os.Exit(100)
		}
	}
	os.Exit(0)
}
