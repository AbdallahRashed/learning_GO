package supervisor

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// initArg is argv[1] when the supervisor binary is re-executed as the
// init process of an isolated program.
const initArg = "__supervisor_init__"

// MaybeRunInit must be called at the very start of main (and TestMain)
// of any binary that supervises isolated programs. In a normal run it
// returns immediately. When the process was started as an isolated
// program's init, it runs the init and never returns.
//
// That's how runc and Docker's --init do it: the container's first
// process is a copy of the runtime itself (/proc/self/exe), which sets
// things up from *inside* the new namespaces and then starts the real
// program.
func MaybeRunInit() {
	if len(os.Args) > 2 && os.Args[1] == initArg && os.Args[2] == "--" {
		os.Exit(runInit(os.Args[3:]))
	}
}

// isolatedCommand wraps p's command so it starts as PID 1's child inside
// new namespaces.
func (s *Supervisor) isolatedCommand(p Program) (*exec.Cmd, error) {
	self, err := os.Executable() // /proc/self/exe: this very binary
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, append([]string{initArg, "--"}, p.Command...)...)
	cmd.Env = append(os.Environ(), "SUPERVISOR_HOSTNAME="+cmp.Or(p.Hostname, p.Name))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// One clone(2) call creates the process in five new namespaces:
		Cloneflags: syscall.CLONE_NEWUSER | // its own users: "root" inside = us outside
			syscall.CLONE_NEWPID | // its own PIDs: it is PID 1
			syscall.CLONE_NEWNS | //  its own mount table: /proc can be replaced
			syscall.CLONE_NEWUTS | // its own hostname
			syscall.CLONE_NEWIPC, //  its own SysV IPC / POSIX message queues
		// Map uid/gid 0 inside to our own uid/gid outside. That's all an
		// unprivileged user may map, and it's enough to be "root" over
		// the new namespaces (and nothing else).
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		Setpgid:     true,
		Pdeathsig:   syscall.SIGKILL,
	}
	return cmd, nil
}

// runInit is PID 1 inside the new namespaces. It returns the exit code.
func runInit(argv []string) int {
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "init: no command")
		return 127
	}
	if err := setupNamespaces(os.Getenv("SUPERVISOR_HOSTNAME")); err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		return 126
	}

	// Install handlers *before* starting the child. PID 1 is special: the
	// kernel drops signals for which it has no handler (even SIGTERM from
	// the outside), so without these, the supervisor's SIGTERM would be
	// silently ignored.
	forward := make(chan os.Signal, 8)
	signal.Notify(forward, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP,
		syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	children := make(chan os.Signal, 1)
	signal.Notify(children, syscall.SIGCHLD)

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		return 127
	}
	mainPID := cmd.Process.Pid // 2: the first process we start

	for {
		select {
		case sig := <-forward:
			syscall.Kill(mainPID, sig.(syscall.Signal))
		case <-children:
			// Reap every exited child: our main process, and any orphan
			// that was re-parented to us because its parent died first. We
			// don't use cmd.Wait: a reaper that waits for "any child" would
			// steal its status.
			for {
				var ws syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
				if pid <= 0 || errors.Is(err, syscall.ECHILD) {
					break
				}
				if pid == mainPID {
					// When PID 1 exits, the kernel kills everything else left
					// in the namespace: no leftovers, by construction.
					if ws.Signaled() {
						return 128 + int(ws.Signal()) // the shell convention
					}
					return ws.ExitStatus()
				}
			}
		}
	}
}

// setupNamespaces runs as root-in-the-namespace before the program
// starts.
func setupNamespaces(hostname string) error {
	if err := syscall.Sethostname([]byte(hostname)); err != nil {
		return fmt.Errorf("sethostname: %w", err)
	}
	// The new mount namespace starts as a copy of ours, still linked to it
	// by mount propagation. Make every mount private first, so that what
	// we mount here can't leak out (and theirs can't leak in).
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	// /proc shows the processes of the PID namespace it was mounted in.
	// The copy we inherited shows the host's processes, so mount a fresh one.
	if err := syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	return nil
}
