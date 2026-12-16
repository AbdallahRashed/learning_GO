# Project 1: `dupfind`, concurrent duplicate-file finder

Finds files with identical contents. It's a small tool, but it has a
real concurrency problem: a tree walk, a CPU-heavy hashing stage, and a
lot of I/O. That makes it the right first project for goroutines,
channels, worker pools and cancellation.

```sh
go run ./01-dupfind/cmd/dupfind -min-size 4096 ~/some/dir
go run ./01-dupfind/cmd/dupfind -json . | jq '.[0]'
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

## Architecture

```text
 cmd/dupfind/main.go     flags, output, exit codes (thin; run() is testable)
        │
        ▼
 dupfind.Find(fsys fs.FS, Options) (*Result, error)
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
