# Project 4: `supervisor`, a process manager

Runs a set of programs, restarts them when they die, and multiplexes their
output. It's a small supervisord / systemd / Docker: the parts of systems
programming that are about **processes**. That means fork/exec, pipes, exit
statuses, signals and process groups, and finally Linux namespaces (a
container).

```sh
go run ./04-supervisor/cmd/supervisor -config 04-supervisor/examples/demo.json
go build -o bin/supervisor ./04-supervisor/cmd/supervisor && bin/supervisor -config 04-supervisor/examples/container.json
```

```text
level=INFO msg=started program=flaky pid=143648
[flaky] starting
[flaky] something broke
level=INFO msg=exited program=flaky status="exit code 1"
[ticker] tick 1
level=INFO msg=started program=flaky pid=143661        ← restarted after 200 ms
...
level=ERROR msg="giving up" program=flaky restarts=3 last="exit code 1"
```

| Step | Commit | What it adds |
|------|--------|--------------|
| 4a | run and restart | `os/exec`, pipes, wait statuses, restart policies, exponential backoff, JSON config with a custom unmarshaler, the helper-process test pattern |
| 4b | signals and process groups | `Setpgid`, `kill(-pgid)`, SIGTERM → SIGKILL escalation, orphans and leftovers, `Pdeathsig`, `os.Pipe` and fd inheritance, `signal.Notify`, forwarding |
| 4c | a mini container | Linux namespaces via `Cloneflags`, uid mapping, re-exec of `/proc/self/exe`, PID 1 duties: signals, zombie reaping, exit codes |

## Architecture

```text
 cmd/supervisor: JSON config ─► Supervisor{Programs, Output, OnEvent}.Run(ctx)
                                   │
                                   ├─ go manage(p1): loop ┌─ runOnce: exec.CommandContext ─ Start (fork+exec)
                                   ├─ go manage(p2)       │    stdout pipe ─► go copyLines ─┐
                                   └─ ...                 │    stderr pipe ─► go copyLines ─┼─► "[name] line" ─► Output (mutex)
                                                          │    drain both pipes, then Wait ─► ExitStatus{Code, Signal, Err}
                                                          └─ shouldRestart(policy, status)? backoff (doubling, reset when stable)

 since 4b, each child:  Setpgid (own process group, pgid = pid) + Pdeathsig (dies with the supervisor)
   ctx cancelled ──► kill(-pgid, SIGTERM) ── stop_timeout ──► kill(-pgid, SIGKILL)
   main process exits ──► leftovers in the group? same treatment ──► pipes reach EOF ──► done
   SIGHUP/USR1/USR2 to the supervisor ──► Signal(): forwarded to each main process

 since 4c, "isolate": true:
   clone(NEWUSER|NEWPID|NEWNS|NEWUTS|NEWIPC) ──► /proc/self/exe __supervisor_init__ -- cmd...   (PID 1)
        init: sethostname, mounts private, fresh /proc, signal.Notify ──► start cmd (PID n)
              loop: forward signals to cmd · on SIGCHLD wait4(-1) reaps everything · exit with cmd's status
```

---

## Step 4a: run, watch, restart

### Starting a process: `os/exec`

```go
cmd := exec.CommandContext(ctx, p.Command[0], p.Command[1:]...)
stdout, _ := cmd.StdoutPipe()
stderr, _ := cmd.StderrPipe()
cmd.Start()          // fork + exec; Command[0] is looked up in $PATH
...                  // read the pipes
err := cmd.Wait()    // waitpid: reap the child, get its status
```

- `exec.Command` **never uses a shell**. The arguments go straight to
  `execve`, so there's no quoting and no injection risk. If you want a
  shell, ask for one: `["sh", "-c", "..."]`.
- `Start` vs `Run`: `Start` returns once the child is running; `Run` is
  `Start` + `Wait`.
- Under the hood, Go doesn't `fork()` the whole multi-threaded runtime.
  It uses `clone(CLONE_VFORK|CLONE_VM)` + `execve`. Forking a
  multi-threaded program without exec is unsafe, which is also why
  there's no `os.Fork` in Go.

### Pipes, and the rule that loses output

`StdoutPipe` creates a `pipe(2)`. The child writes into one end, and
`copyLines` reads the other with a `bufio.Scanner` and prefixes each line.
One goroutine per pipe: if the supervisor read stdout until EOF before
touching stderr, a child that fills the stderr pipe (64 KiB) would block
forever, and the supervisor with it.

The rule, from the `os/exec` docs: **finish reading the pipes before
calling `Wait`**, because `Wait` closes them. **Experiment:** call
`cmd.Wait()` *before* `readers.Wait()`. The small-output test still
passes, 50/50. So I added `TestLargeOutputIsComplete` (a child prints
20,000 lines and exits at once):

```text
broken order: 19 of 20 runs fail
    supervisor_test.go:106: got 18511 of 20000 lines
```

The child exits, `Wait` reaps it and closes the read end, and the last
1,500 lines still in the pipe are lost. It's a race that small tests never
show. In C++ the same bug is closing the fd before draining it. In Rust,
`Child::wait` closes stdin but you must drain stdout/stderr yourself (or
use `wait_with_output`), so the same trap exists.

Lines from different children never interleave mid-line, because each
`Fprintf` holds `outMu`. The children write concurrently, but only whole
lines reach `Output`.

### How did it exit? Wait statuses

```go
var exitErr *exec.ExitError
errors.As(err, &exitErr)                      // non-zero exit or signal
ws := exitErr.Sys().(syscall.WaitStatus)      // the raw waitpid(2) status
ws.Signaled(), ws.Signal()                    // killed by a signal?
exitErr.ExitCode()                            // otherwise the code
```

`TestExitStatuses` checks all three outcomes: `exit code 42`, `killed by
signal 9 (killed)` (the child sends itself SIGKILL), and `failed to start:
... no such file or directory`. (The first version printed "killed by
killed": `Signal.String()` returns the libc description, not the name.)

`Sys()` returns `any`, because the type is OS-specific. On Unix it's a
`syscall.WaitStatus`; on Windows something else. The type assertion
`.(syscall.WaitStatus)` is where portable code meets the platform. C++
gets the same information from `WIFSIGNALED`/`WTERMSIG` macros; Rust from
`ExitStatusExt::signal()` on Unix.

### Restart policies and backoff

| Policy | Restarts when |
|--------|---------------|
| `never` | never |
| `on-failure` (default) | non-zero exit, killed by a signal, or failed to start |
| `always` | any exit |

The delay doubles from `backoff_min` up to `backoff_max`
(`TestBackoffDoubles` checks 10 → 20 → 40 → 80 ms), and **resets** once the
program has stayed up for `backoff_max`. A crash loop shouldn't hammer the
machine, but a crash after a week of uptime shouldn't wait 10 s either.
`max_restarts` gives up for good (`GaveUp` event). Shutdown is never
treated as a failure: once `ctx` is cancelled, `manage` returns instead of
restarting (`TestCancelStopsEverything`).

### Enums: `iota`, and the lack of sum types

```go
type EventKind int
const (
    Started EventKind = iota // 0
    Exited                   // 1
    Restarting               // 2
    GaveUp                   // 3
)
```

That's Go's enum: typed integer constants plus a `String()` method. A
`switch` on it is **not checked for exhaustiveness**. Rust's `enum` +
`match` would refuse to compile a missing case, and C++ warns with
`-Wswitch`. `Event` is a struct with fields that only make sense for some
kinds (`PID` for `Started`, `Delay` for `Restarting`), where Rust would use
an enum with data per variant. Go's interfaces + type switches can model
that, at the cost of more code. `RestartPolicy` is a typed string, so it
reads naturally in JSON.

### JSON config and a custom unmarshaler

```json
{ "name": "flaky", "command": ["sh", "-c", "exit 1"], "restart": "on-failure",
  "max_restarts": 3, "backoff_min": "200ms" }
```

- Struct tags (`json:"max_restarts"`) map fields to keys.
  `dec.DisallowUnknownFields()` turns a typo (`"restat"`) into an error
  instead of silently ignoring it.
- A plain `time.Duration` field would read JSON as **nanoseconds**
  (`200000000`). The `Duration` type implements `json.Unmarshaler`
  (`UnmarshalJSON([]byte) error`), and encoding/json uses it automatically.
  That's another interface satisfied implicitly, the Go version of a serde
  `deserialize_with`.

### Testing with real processes: the helper-process pattern

The tests start **real** child processes without any external binary:
the test binary re-runs itself.

```go
func helper(script ...string) []string {
    return append([]string{os.Args[0], "-test.run=^TestHelperProcess$", "--"}, script...)
}
// helper("print", "hello", "exit", "3"): a child that prints hello and exits 3
```

`TestMain` sets `SUPERVISOR_HELPER=1` in the environment, which children
inherit. `TestHelperProcess` does nothing in the parent, and in a child it
interprets the script (`print`, `stderr`, `print-many`, `sleep`, `exit`,
`kill-self`). This is how the `os/exec` package tests itself. It's
deterministic and portable, and the scenarios are written in the test file.

**Found while timing the tests:** the suite took 5.6 s, and every child
that *succeeded* took exactly one extra second. A race-enabled binary
exiting with status 0 sleeps 1 s (`atexit_sleep_ms`) so that other
goroutines can still report races, and the children are copies of the
race-enabled test binary. `GORACE=atexit_sleep_ms=0` in `TestMain` brought
it down to 1.6 s.

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Start a process | `fork`+`exec`/`posix_spawn` by hand, or Boost.Process | `std::process::Command` | `os/exec.Command` (no shell, `$PATH` lookup) |
| Capture output | `pipe`, `dup2`, `poll` by hand | `Stdio::piped()` | `StdoutPipe()`, or `cmd.Stdout = w` (any `io.Writer`) |
| Exit status | `WIFEXITED`/`WEXITSTATUS`/`WTERMSIG` macros | `ExitStatus::code()`, `ExitStatusExt::signal()` | `ExitError.ExitCode()`, `Sys().(syscall.WaitStatus)` |
| Kill on cancel | by hand | by hand (`Child::kill`) | `exec.CommandContext` (SIGKILL; customisable in 4b) |
| Enums | `enum class` + `-Wswitch` | `enum` with data + exhaustive `match` | `iota` constants, no exhaustiveness check |
| Config parsing | nlohmann/json | serde | `encoding/json` + tags + `Unmarshaler` |

### Exercises

1. Add `"env": {"KEY": "value"}` to `Program` and set `cmd.Env` (start from
   `os.Environ()`). What happens if you set `cmd.Env` to just your map?
2. Add `"stop_on_exit": true`: when this program exits, stop the whole
   supervisor (like Docker Compose's `--abort-on-container-exit`).
3. Rotate output into a file per program (`[name].log`) that is reopened
   on `SIGHUP`.

---

## Step 4b: signals, process groups, and not leaving orphans

4a stopped children with `exec.CommandContext`, which sends **SIGKILL**:
no chance to flush data or close connections. It also signalled only the
child's own PID, so anything the child had started kept running. This
step fixes both.

### Graceful stop: SIGTERM, then SIGKILL

```go
syscall.Kill(-pgid, syscall.SIGTERM)          // "please exit"
select {
case <-done:                                  // it did
case <-timer.C:                               // stop_timeout passed
    syscall.Kill(-pgid, syscall.SIGKILL)      // can't be caught or ignored
}
```

`TestGracefulStop`: a child with a SIGTERM handler prints `got SIGTERM,
cleaning up` and exits 0. `TestStubbornProgramIsKilledAfterTimeout`: a
child that ignores SIGTERM is killed with SIGKILL after exactly its
`stop_timeout` (300 ms).

### Process groups: signal the program *and its children*

```go
cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}   // setpgid(0, 0) in the child
syscall.Kill(-pgid, sig)                                // negative PID = the whole group
```

A shell script, `npm start` or a Python server with workers is a *tree* of
processes. With `Setpgid`, the child becomes the leader of a new process
group (group ID = its PID) that all its descendants join by default.
`kill(-pgid, sig)` signals every one of them. That's what your shell does
for Ctrl-C (it signals the foreground job's group), and what systemd does
with its cgroup.

**Experiment:** signal only the PID (`kill(pgid, ...)` instead of
`kill(-pgid, ...)`). `TestGrandchildrenAreStoppedToo` **hangs**: the
parent dies, but the grandchild survives, still holds the stdout pipe, and
the supervisor waits forever for EOF. The orphan was re-parented to
`/usr/lib/systemd/systemd --user` (PID 4883), a *child subreaper*, not
PID 1. I had to kill it by hand.

**Leftovers.** A program can also *exit by itself* while a background job
it started keeps running (`sh -c "server &"`). The job holds the pipes, so
the supervisor would wait forever, and it would become an orphan. After
the main process exits, `runOnce` checks the group with `kill(-pgid, 0)`
(signal 0 means "does it exist?") and stops what's left
(`TestLeftoversOfAnExitedProgramAreStopped`). systemd calls this
`KillMode=control-group`.

**PID reuse.** Signalling by number is inherently racy: the process could
exit and its PID be reused by an unrelated process. Linux never reuses a
PID that is still a process *group* ID, so `kill(-pgid)` is safe while
any group member is alive. (Since Linux 5.3, `pidfd_open` gives race-free
process handles; Go 1.23+ uses pidfds internally for `os.Process` on
Linux.)

### Own pipes: `os.Pipe` and file-descriptor inheritance

```go
r, w, _ := os.Pipe()
cmd.Stdout = w    // an *os.File: the child gets it directly as fd 1
cmd.Start()
w.Close()         // the parent's copy: otherwise r never reaches EOF
```

4a used `cmd.StdoutPipe()`, whose read end `cmd.Wait` closes. That's why it
had to drain before waiting. Now the supervisor owns the read ends, so it
can `Wait` for the main process **concurrently** with reading, and only then
decide what to do about leftovers still holding the pipes. The `w.Close()`
is the classic fork/exec rule. EOF arrives only when **every** copy of the
write end is closed, the parent's included. Forget it and every reader
blocks forever, in any language.

### `Pdeathsig`: when the supervisor itself is killed

`SIGKILL` gives the supervisor no chance to clean up, so its children
would be orphaned. `SysProcAttr.Pdeathsig = SIGKILL` (Linux's
`prctl(PR_SET_PDEATHSIG)`) asks the kernel to kill the child when its
parent dies. `TestChildrenDieWithTheSupervisor` starts a supervisor **in a
child process** (helper op `supervise`), SIGKILLs it, and checks that its
program dies too.

**Experiment:** remove `Pdeathsig`: `process 160892 is still alive`, an
orphan running `sleep 1h` that I had to kill by hand.

Caveat: the kernel ties Pdeathsig to the **thread** that forked the
child, not the process. Go's runtime normally keeps its threads alive,
but a goroutine that calls `runtime.LockOSThread` and exits without
unlocking kills its thread. A child forked from that thread would then
be killed early (golang/go#27505).

### Signals in Go: just a channel

```go
forward := make(chan os.Signal, 1)
signal.Notify(forward, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2)
for sig := range forward {
    s.Signal(sig.(syscall.Signal))   // forward to every program
}
```

In C/C++, a signal handler interrupts whatever the thread was doing and may
only call async-signal-safe functions (no `malloc`, no `printf`, no
locks). The safe pattern is the self-pipe trick or `signalfd`. Go's
runtime does that for you: the real handler only queues the signal, and
`signal.Notify` delivers it on a channel to ordinary code. Rust's
`signal-hook` crate and tokio's `signal` module take the same approach.

**A design bug found by the demo:** the first `Signal()` sent SIGHUP to
each program's **group**. With `examples/signals.json`:

```text
[reloader] Hangup              ← its `sleep` child was killed by the SIGHUP
[reloader] reloading config
```

Every process in the group got SIGHUP, including helpers with no handler,
whose default action is to die. Reload-style signals now go to the **main
process only**, which decides what to pass on (systemd's `ExecReload`
works the same way). Stop signals still go to the whole group. The demo
after the fix:

```text
level=INFO msg="forwarding signal" signal=hangup
[reloader] reloading config                                       ← only the main shell
level=INFO msg=exited program=stubborn status="killed by signal 1 (hangup)"   ← no HUP handler: the POSIX default
...                                                               (SIGTERM to the supervisor)
[reloader] cleaning up
level=WARN msg="did not stop in time, sending SIGKILL" program=stubborn timeout=1s
level=INFO msg="all programs stopped"                             ← 1005 ms after SIGTERM
```

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| New process group | `setpgid` between fork and exec | `CommandExt::process_group(0)` | `SysProcAttr{Setpgid: true}` |
| Signal a group | `kill(-pgid, sig)` | `libc::kill(-pgid, sig)` (unsafe) or `nix` | `syscall.Kill(-pgid, sig)` |
| Die with the parent | `prctl(PR_SET_PDEATHSIG)` in the child | `pre_exec` closure (unsafe) calling `prctl` | `SysProcAttr{Pdeathsig: ...}` |
| Handling signals | async-signal-safe handlers, self-pipe, `signalfd` | `signal-hook`, `tokio::signal` | `signal.Notify(ch, ...)`: values on a channel |
| Code between fork and exec | anything (and anything can deadlock) | `pre_exec`, `unsafe` | not allowed: only the fixed `SysProcAttr` fields, applied by the runtime |

The last row is an interesting design choice. Go doesn't let you run
arbitrary code in the child before `exec`: a forked copy of a
multi-threaded runtime can't safely run Go code. Instead, `SysProcAttr`
offers a fixed menu (process groups, credentials, namespaces, chroot,
Pdeathsig...) that the runtime applies in a carefully written
assembly-level path. Step 4c relies on exactly that menu.

### Exercises (4b)

4. Add `"stop_signal": "SIGINT"` per program (some programs, like
   Docker containers, expect a different one). Parse names with a `map`.
5. `TestStubbornProgramIsKilledAfterTimeout` takes 300 ms of real time.
   Could `testing/synctest` make it instant? (Hint: what is the test
   blocked on?)
6. Replace `syscall.Kill(pid, sig)` in `Signal` with a pidfd
   (`golang.org/x/sys/unix.PidfdOpen` + `PidfdSendSignal`) to close the
   PID-reuse window completely.

---

## Step 4c: a mini container with Linux namespaces

A "container" isn't a kernel object. It's an ordinary process started in
new **namespaces** (and usually cgroups, a filesystem image and a seccomp
filter). With `"isolate": true`, the supervisor does the namespace part:

```text
$ bin/supervisor -config 04-supervisor/examples/container.json
[box] I am root on minibox
[box]     PID USER     COMMAND
[box]       1 root     /home/.../bin/supervisor __supervisor_init__ -- sh -c ...
[box]       9 root     sh -c echo "I am $(id -un) on $(hostname)"; ps -o pid,user,args
[box]      12 root     ps -o pid,user,args
host still sees its own /proc: 475 processes, hostname cmtcleu82115774
```

No sudo: unprivileged **user namespaces** make it possible.

### Namespaces: one `clone(2)` flag each

```go
cmd.SysProcAttr = &syscall.SysProcAttr{
    Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS |
                syscall.CLONE_NEWUTS  | syscall.CLONE_NEWIPC,
    UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
    GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
}
```

| Namespace | What the program gets | Seen in the demo |
|-----------|----------------------|------------------|
| user | its own uid/gid table: uid 0 inside = your uid outside | `I am root` (with no power outside) |
| PID | its own process numbers, starting at 1 | `ps` shows 3 processes, init is PID 1 |
| mount | its own mount table | a fresh `/proc` that doesn't touch the host's |
| UTS | its own hostname | `minibox` |
| IPC | its own SysV IPC and POSIX message queues | |

The user namespace comes first and makes the rest possible: as "root"
over the new namespaces, the child may set a hostname and mount `/proc`
inside them, and nothing else. Go writes the `uid_map`/`gid_map` files
(and `setgroups=deny`) for you. This machine restricts unprivileged user
namespaces through AppArmor (`kernel.apparmor_restrict_unprivileged_userns=1`),
so I checked first that a plain Go binary may still create them. The tests
call `needUserNamespaces` and skip where they can't.

### Re-exec yourself: `/proc/self/exe` as the init

Some setup has to happen **inside** the new namespaces, before the
program starts: setting the hostname and mounting `/proc`. Go doesn't
allow code between fork and exec (4b), so the supervisor re-executes
**itself**:

```go
self, _ := os.Executable()      // /proc/self/exe
exec.Command(self, "__supervisor_init__", "--", "sh", "-c", ...)

func main() {
    supervisor.MaybeRunInit()   // first line of main: "am I an init?"
    ...
```

That's exactly what runc (`runc init`), Docker's `--init` (tini) and
`docker-init` do. The tests work the same way: `TestMain` calls
`MaybeRunInit`, so the test binary is its own container init.

`setupNamespaces` then:

1. `Sethostname("minibox")`
2. `Mount("", "/", "", MS_REC|MS_PRIVATE)`: the new mount namespace is a
   copy still connected to the host's by mount **propagation**. Making
   everything private first means the next mount can't leak out.
3. `Mount("proc", "/proc", "proc", ...)`: `/proc` shows the PID namespace
   it was mounted in, and the inherited one shows the host.

### PID 1 is special

The first process in a PID namespace has three duties that no other
process has. A container whose main process doesn't know about them
(a Node.js or Python app run directly as PID 1) is a classic Docker bug.

**1. Signals.** The kernel **drops** signals sent to PID 1 for which it
has no handler, even SIGTERM, so `docker stop` would wait out the timeout
and SIGKILL. Our init installs handlers with `signal.Notify` *before*
starting the program, and forwards them (`TestIsolatedInitForwardsSignals`:
a `trap HUP` in the container fires).

**2. Reaping zombies.** When a process dies, its parent must `wait` for
it; until then it's a zombie (state `Z`), holding a PID. Orphans are
re-parented to PID 1, so PID 1 has to wait for children it never started.
The init loops on `Wait4(-1, WNOHANG)` on every SIGCHLD.

**Experiment:** wait only for the main child (`Wait4(mainPID, ...)`):

```text
--- FAIL: TestIsolatedInitReapsOrphans
        [orphans] zombies=1
```

The test's shell starts `sleep` in the background from a sub-shell that
exits at once, so `sleep` is re-parented to init. Without the reaper it
stays a zombie. On the host, 4b's orphan was adopted by `systemd --user`,
a subreaper. Inside the container, *we* are that subreaper.

**3. Exit status, and everything else dies with it.** The init exits with
the program's exit code (`128 + signal` if it was killed, the shell
convention). `TestIsolatedExitCodeIsPassedThrough` checks `exit 7`. When
PID 1 exits, the kernel **kills every process left in the namespace**, so
leftovers are impossible by construction. That's stronger than 4b's
process-group cleanup, which a process can escape with `setsid`.

### A measurement that changed a test

The first version asserted that the shell is PID 2 ("init is 1, its first
child is 2"). It was 9, or 10 on another run. **Threads take PIDs too.**
Go's runtime started several OS threads in init before it forked the
shell, and on Linux every thread gets an ID from the same PID space. The
test now checks what matters: PID 1 is our init (`/proc/1/cmdline`
contains `__supervisor_init__`), and only a handful of processes are
visible.

### What's missing for a real container

| Real containers also have | Kernel feature | Next step here |
|---------------------------|----------------|----------------|
| Their own filesystem (an image) | `pivot_root` into an unpacked rootfs | exercise 7 |
| Their own network stack | `CLONE_NEWNET` + a veth pair | exercise 8 (the TCP stack from learning_rust used a netns) |
| CPU and memory limits | cgroups v2 (`/sys/fs/cgroup/.../memory.max`) | exercise 9 |
| A restricted set of syscalls | seccomp filters, dropped capabilities | read runc's source |

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Namespaces | `clone(2)` with a stack you allocate, or `unshare(2)` | `nix::sched::clone`/`unshare`, or `pre_exec` (unsafe) | `SysProcAttr.Cloneflags` + `UidMappings`: no unsafe, no stack |
| Setup inside the container | code between `clone` and `exec` | `pre_exec` closure (unsafe, async-signal-safe only) | re-exec `/proc/self/exe` (runc's approach; Go can't run code in the forked child) |
| Real-world runtime | crun (C) | youki | runc, containerd, Docker, Kubernetes: the container ecosystem is mostly Go |

Docker and Kubernetes are written in Go, and the patterns in this project
(`SysProcAttr`, re-exec as init, signal forwarding, reaping) are the
ones runc and containerd use.

### Exercises (4c)

7. **A root filesystem.** Download an Alpine minirootfs, then in the init:
   bind-mount it onto itself, `pivot_root` into it, unmount the old root.
   Now `ls /` shows Alpine.
8. **Network isolation.** Add `CLONE_NEWNET`. What does `ip link` show
   inside? Why can't the program reach the internet any more?
9. **A memory limit.** On a cgroups-v2 system with delegation (`systemd-run
   --user --scope -p Delegate=yes`), create a child cgroup, write
   `memory.max`, put the container's PID in `cgroup.procs`, and run
   `03-memlab/cmd/gcdemo` inside. Compare with `GOMEMLIMIT` from 3b.
