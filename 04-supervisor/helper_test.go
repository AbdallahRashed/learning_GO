package supervisor

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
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
	MaybeRunInit() // this binary is also the init of isolated programs (4c)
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
		case "pid":
			fmt.Printf("pid %d\n", os.Getpid())
		case "on-term-exit": // exit cleanly on SIGTERM, saying so
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, syscall.SIGTERM)
			go func() { <-ch; fmt.Println("got SIGTERM, cleaning up"); os.Exit(0) }()
		case "ignore-term":
			signal.Ignore(syscall.SIGTERM)
		case "on-hup-print":
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, syscall.SIGHUP)
			go func() {
				for range ch {
					fmt.Println("got SIGHUP")
				}
			}()
		case "spawn-sleeper": // a grandchild in our process group, sharing our stdout
			gc := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "sleep", "1h")
			gc.Stdout, gc.Stderr = os.Stdout, os.Stderr
			if err := gc.Start(); err != nil {
				panic(err)
			}
			fmt.Printf("grandchild %d\n", gc.Process.Pid)
		case "supervise": // become a supervisor of one inner helper program
			inner := helper(args...)
			args = nil
			s := &Supervisor{Programs: []Program{{Name: "inner", Command: inner}}, Output: os.Stdout, Logger: slog.New(slog.DiscardHandler)}
			s.Run(context.Background())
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
