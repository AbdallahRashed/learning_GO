# Learning plan: Go for systems programming

A path through this repository for a C++ developer who already knows some
Rust. It takes about **8 weeks at 8–10 hours a week**. The order is the
commit order, because each project builds on the previous one.

## How to study one step

Every step is one commit, and every project folder has one `README.md`
with a section per step.

1. **Read the step's README section** (the why, the concepts, the C++ vs
   Rust vs Go table).
2. **Read the diff**: `git show <sha>`, file by file. Later steps change
   earlier code, so the diff *is* the lesson (1a→1b→1c is a good example).
3. **Run it**: the tests (`go test -race -v ./NN-project/...`), the
   benchmarks (`go test -run '^$' -bench . -benchmem`), the CLI.
4. **Redo one experiment.** Each README has "Experiment:" paragraphs and
   each commit message a "Verified by breaking it" section. Break the code
   the same way and watch the test, the race detector or `checkptr` catch
   it. Then restore it with `git checkout -- .`.
5. **Rebuild one file from memory**: `git switch -c practice <sha>~1`,
   delete the file the step added, and rewrite it using only the README.
   Run the step's tests against your version.
6. **Do one exercise** from the end of the section.
7. **Answer the self-check questions** below without looking.

```sh
git log --oneline --reverse    # the steps, in order
make                           # gofmt + vet + staticcheck + tests under -race
```

---

## Week 0: the language (before this repo)

**Read:** [A Tour of Go](https://go.dev/tour) (one evening), then
[Effective Go](https://go.dev/doc/effective_go) and the
[Go Memory Model](https://go.dev/ref/mem) (the first half).
**Book (optional, recommended):** *The Go Programming Language*
(Donovan & Kernighan), chapters 1–9. Older than generics, but the best
explanation of interfaces and goroutines.
**Then:** Step 0 and [docs/GO_VS_CPP_VS_RUST.md](docs/GO_VS_CPP_VS_RUST.md).

**Self-check:** Why is `return &local` correct in Go? When is an
interface holding a nil pointer not `== nil`? What does `defer` run, and
when? Why does Go have no `async`/`await`?

---

## Weeks 1–2: concurrency, with `01-dupfind`

| Step | Focus |
|------|-------|
| 1a | packages and exported names, `io/fs` and implicit interfaces, embedding, error values (`%w`, `errors.Is/As`), maps and iterators, table tests, testable `main` |
| 1b | goroutines, channels and who closes them, ownership by goroutine, a generic worker pool, `sync.WaitGroup`, **the race detector**, benchmarks |
| 1c | `context` cancellation, `select`, Ctrl-C with `signal.NotifyContext`, goroutine leak tests, atomics, tickers, `sync.Pool`, the `io.WriterTo` surprise |

**Read alongside:** the Go blog's [Pipelines and cancellation](https://go.dev/blog/pipelines)
and [Context](https://go.dev/blog/context); *Concurrency in Go*
(Katherine Cox-Buday), chapters 3–4.
**Rebuild:** `mapParallel` (1b), then the walker + receive loop of
`Find` with cancellation (1c). Run `TestCancellation` against your
version.
**Self-check:** Why is `results[i] = ...` from many goroutines race-free
but `results = append(results, ...)` not? What did the race detector
print, and what happened without it? Why does a walker that sends with
a plain `items <- it` leak? Why did embedding `fs.File` break
`fs.WalkDir`? Why did `io.CopyBuffer` ignore the pooled buffer?

---

## Week 3: networking, with `02-tcpproxy`

| Step | Focus |
|------|-------|
| 2a | `net.Listener`/`net.Conn`, goroutine per connection on the netpoller, both directions at once, **half-close**, `splice(2)` via `io.Copy`, closing to cancel blocking I/O, `log/slog` |
| 2b | small consumer-defined interfaces (`Balancer`), atomics and `noCopy`, passive and active health checks, panic mode, **`testing/synctest`** |
| 2c | graceful drain with two contexts, channels as semaphores, deadlines, the cost of wrapper types, `net/http` + `pprof` admin API, `httptest` |

**Read alongside:** the `net` and `net/http` package docs; Cloudflare's
blog posts on `splice` and half-close; HAProxy's documentation on health
checks (`rise`/`fall`).
**Rebuild:** `relay` + `copyAndCloseWrite` (2a), then `Serve` with drain
and `MaxConns` (2c).
**Self-check:** What breaks if you `Close()` instead of `CloseWrite()`?
Why must the two copy directions run concurrently? How fast was
`splice` against the userspace copy, and which wrapper loses it? How does
`synctest` test 6 seconds of health checks in 0 ms, and why can't it
test real sockets? Why do connections use `WithoutCancel(ctx)`?

---

## Weeks 4–5: memory, with `03-memlab`

| Step | Focus |
|------|-------|
| 3a | struct layout and padding, sizes of built-in types, false sharing, **escape analysis** (`-gcflags=-m`), `testing.AllocsPerRun`, slice aliasing, growth and retention |
| 3b | how the GC works, `GOGC` and `GOMEMLIMIT` measured, `gctrace`, `runtime/metrics`, `sync.Pool` semantics, `weak.Pointer`, `runtime.AddCleanup` vs finalizers |
| 3c | pointer-free data and GC scan cost, a generational slab allocator, `mmap` off-heap memory, `unsafe.Slice`, `checkptr`, crash tests in a subprocess |

**Read alongside:** [A Guide to the Go Garbage Collector](https://go.dev/doc/gc-guide)
(the single most useful document for this phase); the `unsafe` package
docs (the six valid `unsafe.Pointer` patterns).
**Rebuild:** `Slab[T]` (3c), then reproduce the `gcdemo` table for 3
`GOGC` values on your machine.
**Self-check:** Why did the slice-growth test expect `1 2 4` and get
`4 8 16`? Why did `gcdemo` report 185 MB RSS for a 256 MiB heap? What is
the death spiral at `GOMEMLIMIT=320MiB`? Why is the index tree 48x
cheaper to collect? Why does `Slab.Get` return a copy? What does
`checkptr` catch, and when is it on?

---

## Weeks 6–7: processes and the OS, with `04-supervisor`

| Step | Focus |
|------|-------|
| 4a | `os/exec` (no shell), pipes and the drain-before-Wait rule, wait statuses, restart policies and backoff, `iota` enums, JSON with a custom `Unmarshaler`, **the helper-process test pattern** |
| 4b | process groups and `kill(-pgid)`, SIGTERM → SIGKILL, leftovers and orphans, `Pdeathsig`, `os.Pipe` and fd inheritance, `signal.Notify`, group vs main-process signals |
| 4c | Linux namespaces via `Cloneflags`, uid mapping, re-exec of `/proc/self/exe`, **PID 1 duties**: signals, reaping zombies, exit codes |

**Read alongside:** *The Linux Programming Interface* (Kerrisk),
chapters 20–22 (signals), 24–26 (processes), 34 (process groups);
`man 7 namespaces`, `man 7 user_namespaces`, `man 7 pid_namespaces`;
Liz Rice's talk "Containers from scratch" (in Go).
**Rebuild:** `runOnce` (4b), then `runInit` (4c). Run the `signals` and
`Isolated` tests against them.
**Self-check:** Why did calling `Wait` early lose 1,500 of 20,000 lines?
Why did killing only the PID hang the test? What does `Pdeathsig` protect
against, and what is its thread caveat? Why do reload signals go to the
main process but stop signals to the group? Why must PID 1 install signal
handlers, and why must it `Wait4(-1)`? Why was the shell PID 9 and not 2?

---

## Week 8: storage, with `05-kvstore` (the capstone)

The same database as learning_rust's `kvs`, **byte-for-byte the same file
format**, so the comparison with Rust is exact. Keep the Rust `kvs` docs
(08a–08d) open next to this project's README.

| Step | Focus | Rust counterpart |
|------|-------|------------------|
| 5a | `encoding/binary`, `hash/crc32`, `io.ReadFull`, sentinel and wrapped errors, crash recovery, crash at every byte, **native fuzzing** | 8a + 8b |
| 5b | segments, crash-safe compaction, `RWMutex` + writer `Mutex`, `-cpu` benchmarks, **Go and Rust reading each other's files** | 8c |
| 5c | `net/http` API, `MaxBytesReader`, server timeouts, the `Shutdown` gotcha, **no `spawn_blocking`, measured** | 8d |

**Read alongside:** the Go blog post "Go Fuzzing" (go.dev/doc/security/fuzz);
the `net/http` `Server.Shutdown` docs; *Designing Data-Intensive
Applications*, chapter 3.
**Rebuild:** `replay` + `isTornTail` (5a), then `compactLocked` (5b).
Run `TestCrashAtEveryByte` and the compaction tests.
**Self-check:** Why didn't Go need kvs's `read_full`? Why did plain
`go test` pass with the tombstone bug, and what did `-fuzz` write to
`testdata/`? Why does Go's `Get` hold the read lock across the pread when
Rust's doesn't, and what did the experiment print? Why can Go read the
Rust store? Why does `GOMAXPROCS=1` still give a 37 µs GET while other
requests fsync, and why are there 4 OS threads?

## After the repo

Read the standard library's own code (it's readable Go):
`net/http/server.go`, `os/exec/exec.go`, `sync/pool.go`,
`sync/rwmutex.go`, `runtime/mgc.go` (the GC), `runtime/proc.go` (the
scheduler, including `sysmon`). Then pick any exercise marked as a
bigger one: a root filesystem for the container (4c), group commit
(5c), or sharding the store's index (5b).

## Suggested calendar

| Week | Work |
|------|------|
| 0 | Tour of Go, Effective Go, step 0, the comparison doc |
| 1 | 1a, 1b |
| 2 | 1c + exercises |
| 3 | 2a, 2b, 2c |
| 4 | 3a, 3b |
| 5 | 3c + the GC guide |
| 6 | 4a, 4b |
| 7 | 4c + the namespace exercises |
| 8 | 5a, 5b, 5c (with the Rust kvs docs side by side) |
