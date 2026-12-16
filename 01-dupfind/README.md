# Project 1: `dupfind`, concurrent duplicate-file finder

Finds files with identical contents. It's a small tool, but it has a
real concurrency problem: a tree walk, a CPU-heavy hashing stage, and a
lot of I/O. That makes it the right first project for goroutines,
channels, worker pools and cancellation.

```sh
go run ./01-dupfind/cmd/dupfind -min-size 4096 ~/some/dir
go run ./01-dupfind/cmd/dupfind -json . | jq '.[0]'
go run ./01-dupfind/cmd/dupfind -progress -timeout 30s /    # Ctrl-C stops it within milliseconds
```

```text
2 copies of 43.5 MiB (43.5 MiB wasted, sha256 729ebf8dacc2)
  debug/deps/rgrep-fe496a8c1c4eb9e9
  debug/rgrep
...
19481 files scanned, 3372 groups, 445.3 MiB wasted, 1.4 GiB hashed
```

(That's the Rust repo's `target/` directory. The first "duplicate" is
actually a **hard link**: `stat` shows both paths have inode 23105468, so
deleting one frees nothing. Fixing that is exercise 2.)

| Step | Commit | What it adds |
|------|--------|--------------|
| 1a | sequential | packages, `io/fs`, error values, maps/slices, table tests, testable `main` |
| 1b | pipeline | goroutines, channels, ownership by goroutine, worker pool with generics, `sync.WaitGroup`, the race detector, benchmarks |
| 1c | cancellation | `context`, `select`, Ctrl-C with `signal.NotifyContext`, goroutine leaks, atomics, tickers, `sync.Pool` |

## Architecture

```text
 cmd/dupfind/main.go     flags, output, exit codes (thin; run() is testable)
        │
        ▼
 dupfind.Find(ctx context.Context, fsys fs.FS, Options) (*Result, error)
        │
        │  walker goroutine                     Find's goroutine (sole owner of the maps)
        │  fs.WalkDir ──► chan walkItem (64) ──► map[size][]file
        │                                             │ sizes with ≥ 2 files
        │                                             ▼
        │                            mapParallel(workers): SHA-256 of the first 4 KiB
        │                                             │ regroup by (size, prefix hash)
        │                                             ▼
        │                            mapParallel(workers): SHA-256 of the whole file
        │                                             │ (skipped when size ≤ 4 KiB)
        └──────────────────────────────────────────── ▼ regroup, sort by wasted bytes
```

Each stage is cheaper than the next and removes candidates before it:

1. **Size.** A file whose size is unique can't have a duplicate, so it's
   never opened.
2. **The first 4 KiB.** Same-size files that differ early (most of them)
   are never read in full.
3. **The whole file.** Only real duplicates, plus rare late-differing
   files, get here.

---

## Step 1a: the sequential version

### Go concepts in this step

**Packages and the module path.** The folder `01-dupfind` holds
`package dupfind`; its import path is
`github.com/AbdallahRashed/learning_GO/01-dupfind`. The import path is
where the code lives, the package name is what you type (`dupfind.Find`).
They usually match. Here they can't, because an identifier can't start
with a digit. Names starting with an **upper-case letter are exported**
(`Find`, `Group`); lower-case ones (`hashFile`) are private to the package.
That's Go's only visibility rule: no `public`/`private`/`pub`.

**Interfaces you didn't write.** `Find` takes an `fs.FS`, a one-method
interface (`Open(name string) (fs.File, error)`). `os.DirFS(dir)`,
`fstest.MapFS` (an in-memory tree for tests), `embed.FS` and `zip.Reader`
all satisfy it **without declaring it**. Go interfaces are structural:
having the method is enough. So the tests run on in-memory files with no
mocking library.

**Embedding instead of inheritance.** The test's `failingFS` wraps another
FS and fails one path:

```go
type failingFS struct {
    fs.FS          // embedded: its methods are promoted to failingFS
    fail string
}
func (f failingFS) Open(name string) (fs.File, error) { ... f.FS.Open(name) }
```

It "overrides" `Open` and inherits everything else. There's no virtual
dispatch through a base class: `failingFS` is simply a new type that
happens to have an `Open` method, so it satisfies `fs.FS`.

**Errors are values.** Every fallible call returns `(result, error)`:

```go
f, err := fsys.Open(path)
if err != nil {
    return "", 0, err
}
defer f.Close()
```

- `fmt.Errorf("read %s: %w", path, err)` adds context and **wraps** the
  original (`%w`, not `%v`), so callers can still inspect it.
- `errors.Is(err, fs.ErrPermission)` walks the wrap chain looking for a
  *sentinel* value. `errors.As(err, &pathErr)` looks for a *type* and
  fills `pathErr` in. These are the Go equivalents of matching a Rust
  error enum, or `catch (const std::filesystem::filesystem_error&)`.
- Per-file errors (permission denied) are **collected, not returned**:
  `Result.Errors`. Partial success is a normal result for a filesystem
  tool. The CLI prints the warnings and exits 1.

**`defer`.** `defer f.Close()` runs when `hashFile` returns, whichever
`return` it takes. It's Go's replacement for RAII destructors. Two
differences from C++: it's tied to the **function**, not the enclosing
block (a `defer` inside a loop runs only when the function ends, a classic
leak), and you have to remember to write it.

**Maps are unordered on purpose.** Iterating a Go map gives a **different
order every run**. The runtime randomises it so code can't depend on it.
`Find` iterates sizes via `slices.Sorted(maps.Keys(bySize))`: `maps.Keys`
returns an *iterator* (`iter.Seq[K]`, Go 1.23), and `slices.Sorted`
collects and sorts it. The groups are sorted at the end with
`slices.SortFunc` + `cmp.Or(cmp.Compare(...), ...)` (sort by waste, then
path).

**Zero values.** `Options{}` means "no minimum size". `var res Result` has
`nil` slices, which you can `append` to and `len()` safely. A `nil`
**map**, however, panics on write, so maps are created with `make`.

**Testable `main`.** `main()` is one line: `os.Exit(run(os.Args[1:],
os.Stdout, os.Stderr))`. Everything else is in `run`, which takes
`io.Writer`s, so `main_test.go` calls it with `bytes.Buffer`s. Same idea
as the Rust repo's "library + thin binary".

**Table-driven tests.** One slice of cases, one loop, `t.Run(name, ...)`
per case. `go test -run 'TestFind/MinSize'` runs a single row.
`t.TempDir()` and `t.Cleanup()` handle temporary directories (like Rust's
`tempfile`).

### Design decisions

| Decision | Why |
|----------|-----|
| `fs.FS` instead of `string` root | Testable without disk; scans zip/embedded trees for free |
| Symlinks are never followed | A symlink to a file isn't a copy, and following links risks cycles. `d.Type().IsRegular()` filters them along with devices, sockets and FIFOs |
| Empty files never match | All empty files are "identical"; reporting them is noise |
| SHA-256, not a fast hash | A collision would make the tool recommend deleting a unique file. `crypto/sha256` uses the CPU's SHA extensions (~2 GB/s here) |
| Errors collected per file | One unreadable directory shouldn't hide every other result |

### C++ vs Rust vs Go

| | C++ | Rust (`rgrep`, step 2 of learning_rust) | Go |
|---|---|---|---|
| Walking a tree | `std::filesystem::recursive_directory_iterator` (throws, or `error_code` overloads) | `ignore`/`walkdir` crates, `Result` per entry | `fs.WalkDir` with a callback; the callback's `err` argument reports unreadable directories |
| Abstracting the filesystem | write your own interface + mock | write a trait, or use a crate (`vfs`) | `io/fs` is in the standard library, with `fstest.MapFS` for tests |
| Hash map | `std::unordered_map` | `HashMap` (random SipHash seed) | built-in `map[K]V`; iteration order randomised per iteration |
| Error context | exception messages / nested exceptions | `anyhow::Context`, `thiserror` | `fmt.Errorf("...: %w", err)` |
| Sorting with tie-breaks | `std::tie(a.x, a.y) < std::tie(b.x, b.y)` | `a.x.cmp(&b.x).then(a.y.cmp(&b.y))` | `cmp.Or(cmp.Compare(a.x, b.x), cmp.Compare(a.y, b.y))` |
| JSON | nlohmann/json | serde derive | `encoding/json` + struct tags (`json:"sha256"`), via reflection |
| CLI flags | getopt / CLI11 | clap derive | `flag` package (single-dash `-json`; `--json` also works) |

### Measurement (baseline for step 1b)

`target/` of the Rust repo, 19,481 files, 1.4 GiB hashed, warm page cache:

```text
$ /usr/bin/time bin/dupfind -min-size 4096 ../learning_rust/target
1.11 s real, 0.94 s user, 12 MB max RSS
```

Almost all of it is CPU time in SHA-256, on **one** of 16 cores.

### Exercises

1. Add `-exclude GLOB` (use `path.Match`) and skip matching directories
   with `fs.SkipDir`.
2. **Hard links**: two paths to the same inode are reported as duplicates,
   but deleting one frees nothing. Use `info.Sys().(*syscall.Stat_t)` (a
   type assertion) to group by `(Dev, Ino)` first. Why does this only work
   on `os.DirFS` and not on `fstest.MapFS`?
3. Move the `defer f.Close()` into the loop body of a function that opens
   1,000 files, and watch `ulimit -n` get hit. Fix it with a helper function.

---

## Step 1b: a concurrent pipeline

### Goroutines and channels

```go
items := make(chan walkItem, 64)
go func() {
    defer close(items)                      // the sender closes the channel
    fs.WalkDir(fsys, ".", func(...) error {
        items <- walkItem{file: file{path, size}}
        ...
    })
}()
for it := range items {                     // ends when items is closed and empty
    bySize[it.size] = append(bySize[it.size], it.file)
}
```

- `go f()` starts a **goroutine**: a function running concurrently, on a
  small growable stack (starting at a few KB), scheduled by the Go runtime
  onto OS threads. Starting one costs about a microsecond. You can have a
  million.
- `chan T` is a typed, synchronised queue. `make(chan T)` is
  **unbuffered** (a send waits for a receiver: a hand-off). `make(chan T,
  64)` lets the walker run up to 64 entries ahead.
- **Who closes?** The *sender*, once it's done. Receivers see `range` end.
  Closing twice, or sending on a closed channel, panics. Receiving from
  a closed channel returns the zero value immediately.
- **Ownership by goroutine.** Only `Find`'s goroutine touches `bySize` and
  `res`. The walker never shares memory with it; it *sends* values. That's
  the Go proverb *"Don't communicate by sharing memory; share memory by
  communicating."* It's the same idea as moving values through a Rust
  `mpsc` channel, but Go doesn't enforce it: nothing stops the walker from
  writing to `bySize` too. Discipline (and `-race`) does.

### A generic worker pool

```go
func mapParallel[T, R any](items []T, workers int, fn func(T) R) []R {
    results := make([]R, len(items))
    jobs := make(chan int)
    var wg sync.WaitGroup
    for range min(workers, len(items)) {
        wg.Go(func() {
            for i := range jobs {
                results[i] = fn(items[i])
            }
        })
    }
    for i := range items { jobs <- i }
    close(jobs)
    wg.Wait()
    return results
}
```

- **Generics:** `[T, R any]` are type parameters with the constraint
  `any`. The compiler instantiates the function per *GC shape* (all
  pointer types share one instance, the race report below shows
  `mapParallel[go.shape.int,go.shape.int]`). It's not one copy per type as
  with C++ templates and Rust monomorphisation.
- `sync.WaitGroup` counts running goroutines. `wg.Go(f)` (Go 1.25) is
  `wg.Add(1); go func() { defer wg.Done(); f() }()`. `wg.Wait()` blocks
  until the count is zero. It's like joining a set of `std::thread`s.
- `for range n` (Go 1.22) loops n times. `for i := range jobs` receives
  until the channel is closed.
- **Why no mutex?** Each index goes through the channel exactly once, so
  each `results[i]` is written by exactly one goroutine. Different slice
  elements are different memory locations, so there is no conflict.
  `wg.Wait()` creates the *happens-before* edge that makes the writes
  visible to the caller.
- **Results keep input order**, so output is deterministic for any
  number of workers. `TestResultsDoNotDependOnWorkers` checks this with
  `reflect.DeepEqual` on 300 random files.

### Experiment: the race detector

Replace `results[i] = fn(...)` with
`results = append(results, fn(items[i]))`, a natural thing to write:

```text
$ go test -race -run MapParallel ./01-dupfind
WARNING: DATA RACE
Read at 0x00c0000161c8 by goroutine 10:
  ...dupfind.mapParallel[go.shape.int,go.shape.int].func1()
      01-dupfind/parallel.go:24
Previous write at 0x00c0000161c8 by goroutine 13:
  ...dupfind.mapParallel[go.shape.int,go.shape.int].func1()
      01-dupfind/parallel.go:24
```

Without `-race` **it compiles, runs, and usually doesn't crash**. A small
loop calling it 200 times found that **138 of 200 runs silently lost
results**: two goroutines read the same slice length, and both wrote their
element at that index.

| | What happens with this bug |
|---|---|
| C++ | Compiles. Undefined behaviour: lost results, torn `size`, heap corruption |
| Rust | **Doesn't compile**: the closure needs `&mut results` from several threads (E0499; a `Mutex` is required) |
| Go | Compiles. Lost results; a torn slice header can even mean out-of-bounds writes. `-race` reports it **if a test exercises it** |

This is the biggest practical difference between Go and Rust concurrency.
Go makes concurrency **easy to write**; Rust makes it **hard to get
wrong**. In Go, **always run tests with `-race`** (`make` does).

### Gotcha found while writing the tests: optional interfaces

`countingFS` wraps files to count bytes read:

```go
type countingFile struct {
    fs.File            // embeds the *interface* fs.File: Stat, Read, Close
    read *atomic.Int64
}
```

The first version wrapped directories too, and `Find` found nothing:
`errors = [readdir .: not implemented]`. A directory's file also has
`ReadDir`, but embedding the interface `fs.File` **only promotes the three
methods in `fs.File`**, so `ReadDir` was hidden. `fs.WalkDir` checks
`f.(fs.ReadDirFile)` at run time, and that type assertion failed. Go
uses these "optional interfaces" a lot (`io.WriterTo`, `io.ReaderFrom`,
`http.Flusher`), and every wrapper type can hide them silently. In C++ or
Rust the missing method would be a compile error.

### Measurements

Benchmark (`go test -run '^$' -bench Find -benchmem ./01-dupfind`): 200
files × 512 KiB, all fully hashed, i7-11850H (8 cores / 16 threads):

| Workers | Time | Throughput |
|---------|------|------------|
| 1 | 73.6 ms | 1.4 GB/s |
| 2 | 38.0 ms | 2.8 GB/s |
| 4 | 21.5 ms | 4.9 GB/s |
| 8 | 14.8 ms | 7.1 GB/s |
| 16 | 12.0 ms | 8.8 GB/s |

Near-linear up to the 8 physical cores; hyper-threads add a little more.
Benchmarks are just functions (`func BenchmarkFind(b *testing.B)`, with
`for b.Loop()` since Go 1.24); `b.SetBytes` makes `go test` print MB/s,
and `-benchmem` adds allocations (7.8 MB/op here, mostly `io.Copy`'s
32 KiB buffer per file, see 1c).

The real tree (`learning_rust/target`, warm cache):

| Version | Time | Bytes hashed |
|---------|------|--------------|
| 1a sequential | 1.11 s | 1.4 GiB |
| 1b, 1 worker | 1.01 s | 1.0 GiB (the prefix stage skipped 0.4 GiB) |
| 1b, 16 workers | **0.25 s** | 1.0 GiB |

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Start a concurrent task | `std::thread` / `std::jthread` (OS thread) | `std::thread::spawn` / `rayon` | `go f()` (goroutine, ~1 µs) |
| Wait for a set | `join()` each | `join()`, `thread::scope` | `sync.WaitGroup` |
| Queue between threads | write one (mutex + condvar), or a library | `std::sync::mpsc`, crossbeam | built in: `chan T`, `select` |
| Parallel map | `std::transform(std::execution::par, ...)` | `rayon`: `.par_iter().map()` | write it (15 lines, above) |
| Sharing mistakes | UB | compile errors (`Send`/`Sync`, borrows) | run-time race detector |
| Generics | templates, one copy per type | monomorphised, one copy per type | GC-shape stenciling + dictionaries |

### Exercises (1b)

4. Make the walker itself parallel: one goroutine per top-level directory.
   How do you know when to close `items`? (Hint: a second `WaitGroup`.)
5. Replace `mapParallel` with a pool that *streams*: results come out on a
   channel as soon as they're ready, out of order. What does the caller
   need to restore order?
6. Run `go test -race` on exercise 5 before trusting it.

---

## Step 1c: cancellation, progress and buffer reuse

A tool that scans a disk must stop **promptly** on Ctrl-C or a timeout,
and must not leave goroutines behind. In a library (or a server, where a
"scan" is one request among thousands) a leaked goroutine is a memory leak
that never ends.

### `context.Context`

```go
func Find(ctx context.Context, fsys fs.FS, opts Options) (*Result, error)
```

A `Context` carries a **cancellation signal** (and optionally a deadline)
down the call tree. By convention it's the first parameter of anything
that blocks or takes time. You never store it in a struct.

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
ctx, cancel := context.WithTimeout(ctx, 30*time.Second)  // a child: cancelled by either
defer cancel()                                            // always: releases the timer
```

- `ctx.Done()` is a channel that is **closed** when the context is
  cancelled. A closed channel is always ready to receive, so every
  goroutine waiting on it wakes up: closing is a broadcast.
- `ctx.Err()` then says why: `context.Canceled` or
  `context.DeadlineExceeded`. Find wraps it (`fmt.Errorf("walk: %w",
  ...)`), and the CLI uses `errors.Is` to pick the exit code (130 for
  Ctrl-C, 1 for a timeout).
- Cancellation is **cooperative**: nothing is killed. Each piece of code
  checks the context at its blocking points:

| Where | How it notices |
|-------|----------------|
| Walker, sending an entry | `select { case items <- it: ... case <-ctx.Done(): return ctx.Err() }`. Returning an error from the `WalkDir` callback stops the walk |
| Find, receiving entries | `select` over `items` and `ctx.Done()` |
| Worker pool, handing out jobs | `select` over `jobs <- i` and `ctx.Done()`; `break feed` (a labelled break: plain `break` only leaves the `select`) |
| Hashing a 64 MiB file | `ctxReader.Read` checks `ctx.Err()` before every 64 KiB read |

It's the same idea as C++20's `std::stop_token` and Rust's
`CancellationToken`. In async Rust you can also cancel by *dropping* a
future; Go has no equivalent, since a goroutine can't be stopped from the
outside.

### `select`

`select` waits on several channel operations and runs the first one that
can proceed (picking randomly if several can). With a `default:` case it
never blocks. It's the core of almost every concurrent Go program: "send
this, unless we're shutting down"; "wait for a result, or a timeout".

### Goroutine leaks, and how the test finds them

**Experiment:** go back to a plain `items <- it` in the walker (no
`select`) and drop the `defer walker.Wait()`. When Find returns early on
Ctrl-C, nobody reads `items` any more, so the walker blocks on its next
send **forever**:

```text
--- FAIL: TestCancellation/during_walk (1.03s)
    cancel_test.go:82: 1 goroutines leaked:
        goroutine 25 [chan send]:
        github.com/AbdallahRashed/learning_GO/01-dupfind.Find.func1.1(...)
```

`noLeaks` compares `runtime.NumGoroutine()` with the count before the
call, and on failure dumps every stack with `runtime.Stack(buf, true)`.
The GC **does not collect blocked goroutines**: a goroutine stuck on a
channel nobody else references stays in memory, with its stack, until the
process exits.

The rule Find follows: **every goroutine you start has a defined way to
stop, and the function that started it waits for it** (`defer
walker.Wait()`, `wg.Wait()` in `mapParallel`). This is *structured
concurrency*, which Rust's `thread::scope` and C++'s `std::jthread`
enforce. In Go it's a discipline, and the leak test checks it.

`TestCancellation` cancels at four exact points (via `cancelFS`, which
calls `cancel()` on the Nth `Open` of a given path): during the walk,
during the prefix stage, before a 64 MiB file is read in full, and never.
Each case checks `errors.Is(err, context.Canceled)`, that no goroutine
leaked, and that less than 1 MiB was read after cancelling.

On the real binary:

```text
$ dupfind -progress /home/arashed/swrepo     # then Ctrl-C after 0.6 s
dupfind: interrupted                          # exit 130, 2 ms after SIGINT
```

### Progress: atomics and a ticker

```go
type Progress struct {
    FilesSeen   atomic.Int64
    BytesHashed atomic.Int64
}
```

The walker and every worker `Add` to these counters, while a display
goroutine `Load`s them every 200 ms from a `time.Ticker`. `atomic.Int64`
is a type with methods (Go 1.19), so you can't access it non-atomically
by mistake, like `std::atomic<int64_t>` and Rust's `AtomicI64`. Atomics in
Go are always sequentially consistent: there's no memory-order parameter.

`startProgress` returns a `stop` function that closes a `done` channel
(`chan struct{}`, which carries no data) **and waits** for the goroutine.
The first version used `defer stop()`, and the progress line was cleared
*after* "interrupted" was printed. Now `stop()` is called right after
Find returns.

### `sync.Pool`, and an `io.CopyBuffer` surprise

Each hash used `io.Copy`, which allocates a fresh 32 KiB buffer per file.
A `sync.Pool` keeps freed buffers for reuse:

```go
var bufPool = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

buf := bufPool.Get().(*[]byte)
defer bufPool.Put(buf)
io.CopyBuffer(h, r, *buf)
```

- The pool stores `*[]byte`, not `[]byte`. Converting a slice to `any`
  allocates a copy of its 3-word header on every `Put` (staticcheck
  SA6002).
- The GC may **empty the pool** at any time, so it's a cache, not an
  allocator. Project 3 looks at it more closely.

| `go test -bench Find -benchmem` | B/op | 16 workers |
|---------------------------------|------|------------|
| 1b: `io.Copy` per file | 7.8 MB | 12.0 ms |
| 1c: pooled buffer + `ctxReader` | **0.48 MB** | **9.7 ms** (less GC work) |
| 1c with the bare `*os.File` passed to `io.CopyBuffer` | 7.0 MB | 11.1 ms |

The last row is the surprise. With the bare file, **the pooled buffer is
ignored**. `io.CopyBuffer` first checks whether the source implements
`io.WriterTo` (an optional interface again, see 1b). `*os.File` does,
since Go 1.22, to use `sendfile`/`splice` when writing to sockets. For a
hash it falls back to `io.Copy`, which allocates its own buffer.
`ctxReader` only has `Read`, so it hides `WriteTo` and our buffer is
used. You only find this out by measuring.

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Cancellation | `std::stop_token` / `jthread` (C++20) | `CancellationToken`, or drop the future (async) | `context.Context`, by convention the first parameter |
| Wait on several events | `poll`/`epoll`, condition variables | `tokio::select!`, `crossbeam::select!` | `select` (a language statement) |
| Ctrl-C | `sigaction` + a flag, async-signal-safety rules | `tokio::signal::ctrl_c`, `ctrlc` crate | `signal.NotifyContext`: the signal becomes a cancelled context |
| Leaked thread or task | `std::thread` destructor calls `terminate` if not joined | `JoinHandle` drop detaches; scoped threads can't leak | silently leaked; detect with a test like `noLeaks` (or `go.uber.org/goleak`) |
| Atomics | `std::atomic<T>` + memory orders | `AtomicI64` + `Ordering` | `atomic.Int64`, always sequentially consistent |
| Buffer reuse | custom allocators, `pmr` | `Vec::clear()` + reuse, object pools | `sync.Pool` (GC-aware, may be emptied) |

### Exercises (1c)

7. Add `-max-groups N`: stop the scan (cancel internally with
   `context.WithCancelCause`) once N groups are certain. Which stage can
   know that?
8. Make the second Ctrl-C print the partial progress before exiting.
   (Hint: don't call `stop()` from `NotifyContext` until the first
   cancellation, then `signal.Notify` on a channel.)
9. Replace `noLeaks` with `go.uber.org/goleak` (`go get`) and compare the
   output. Then remove it again: the module stays dependency-free.
