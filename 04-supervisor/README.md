# Project 4: `supervisor`, a process manager

Runs a set of programs, restarts them when they die, and multiplexes their
output. It's a small supervisord / systemd / Docker: the parts of systems
programming that are about **processes**. That means fork/exec, pipes, exit
statuses, signals and process groups, and finally Linux namespaces (a
container).

```sh
go run ./04-supervisor/cmd/supervisor -config 04-supervisor/examples/demo.json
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

## Architecture

```text
 cmd/supervisor: JSON config ─► Supervisor{Programs, Output, OnEvent}.Run(ctx)
                                   │
                                   ├─ go manage(p1): loop ┌─ runOnce: exec.CommandContext ─ Start (fork+exec)
                                   ├─ go manage(p2)       │    stdout pipe ─► go copyLines ─┐
                                   └─ ...                 │    stderr pipe ─► go copyLines ─┼─► "[name] line" ─► Output (mutex)
                                                          │    drain both pipes, then Wait ─► ExitStatus{Code, Signal, Err}
                                                          └─ shouldRestart(policy, status)? backoff (doubling, reset when stable)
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
