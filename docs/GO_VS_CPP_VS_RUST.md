# Go vs C++ vs Rust: the language-level comparison

This page compares the three languages at the level of the language and its
tools. Each project's `README.md` then compares them on concrete code.

## Three philosophies

| | C++ | Rust | Go |
|---|---|---|---|
| Core idea | Zero-cost abstractions; trust the programmer | Zero-cost abstractions **and** memory/thread safety proven at compile time | Simplicity: a small language, fast builds, one obvious way to do things |
| Who frees memory | You (RAII, smart pointers) | The compiler inserts frees (ownership) | A **garbage collector**, concurrent with your program |
| Concurrency model | OS threads + libraries | OS threads, or async tasks on a library runtime (tokio) | **Goroutines** on a runtime scheduler built into every binary |
| Safety | Undefined behaviour is everywhere | No UB in safe code, checked by the compiler | Memory-safe *except under data races*; races found at run time by `-race` |
| Price you pay | Bugs | Learning curve, compile time, fighting the borrow checker | GC (CPU + latency), less control, a runtime in every binary |
| Typical use | Engines, embedded, HFT, everything legacy | Same space as C++, plus safety-critical new code | Network services, CLIs, infrastructure (Docker, Kubernetes, etcd, Prometheus) |

A useful mental model: **Go is what you get if you start from C, add a GC,
goroutines, interfaces and a great standard library, and then stop.**

## Tooling: one `go` command

| Task | C++ | Rust | Go |
|------|-----|------|----|
| Build | CMake/Bazel + compiler | `cargo build` | `go build ./...` |
| Dependencies | vcpkg/Conan/submodules | `Cargo.toml` + crates.io | `go.mod` + `go get` (module proxy, checksum DB in `go.sum`) |
| Format | clang-format (configurable) | `cargo fmt` | `gofmt` (**not configurable**: one style for everyone) |
| Lint | clang-tidy | `cargo clippy` | `go vet` (built in) + `staticcheck` |
| Unit tests | GoogleTest/Catch2 | `#[test]`, `cargo test` | `func TestX(t *testing.T)` in `_test.go`, `go test` |
| Benchmarks | Google Benchmark | criterion | `func BenchmarkX(b *testing.B)`, `go test -bench` (built in) |
| Fuzzing | libFuzzer | `cargo fuzz` | `func FuzzX(f *testing.F)`, `go test -fuzz` (built in) |
| Race detection | ThreadSanitizer | the compiler (+ Miri for unsafe) | `go test -race` (ThreadSanitizer, built in) |
| Profiling | perf, VTune | perf, flamegraph | `pprof` (built in: CPU, heap, goroutines, mutex, blocking) |
| Docs | Doxygen | `cargo doc` | `go doc`, pkg.go.dev from plain comments |
| Cross-compile | toolchain per target | `rustup target add` + linker | `GOOS=windows GOARCH=arm64 go build` (no C toolchain needed) |
| Output | binary + shared libs | static-ish binary | **static** binary, runtime included |

Go compiles very fast. That is a design goal: no header files, imports
that must be used (an unused import is a compile error), no templates
re-instantiated per translation unit.

## Memory: who frees it?

```go
func newUser(name string) *User {
    u := User{Name: name} // a local variable...
    return &u             // ...whose address escapes: Go moves it to the heap
}
```

- In C++ returning `&u` is a dangling pointer. In Rust it doesn't compile.
  In Go it's **correct**: the compiler's *escape analysis* sees that `u`
  outlives the function and allocates it on the heap; the GC frees it
  later. (Project 3 shows the escape analysis output.)
- **There are no destructors.** Cleanup is explicit, with `defer`:
  `f, err := os.Open(p); if err != nil {...}; defer f.Close()`. `defer`
  runs when the *function* returns (not at the end of a block, unlike
  RAII scope), in LIFO order, even on panic.
- **Value semantics by default**, like C++: assigning a struct copies it.
  Slices, maps, channels, interfaces and pointers are small headers that
  *refer* to shared data, so copying them shares the data.
- **No move semantics, no ownership.** Two goroutines can hold the same
  pointer. Nothing stops them from both writing to it. That's the price of
  simplicity, paid at run time with the race detector.

## Types

| Concept | C++ | Rust | Go |
|---------|-----|------|----|
| Records | `struct`/`class` | `struct` | `struct` |
| Methods | member functions | `impl` blocks | functions with a *receiver*: `func (u *User) Rename(n string)` |
| `this` mutability | `const` methods | `&self` / `&mut self` | value receiver (gets a copy) / pointer receiver (can mutate) |
| Polymorphism | virtual functions, templates, concepts | traits (static or `dyn`) | **interfaces, satisfied implicitly**: any type with the right methods implements it, without saying so |
| Inheritance | yes | no | no: **embedding** (a struct field without a name promotes its methods) |
| Generics | templates (duck-typed, monomorphised) | traits as bounds, monomorphised | type parameters with constraints (Go 1.18+); compiled by "GC shape", so less code bloat but no specialisation, no generic methods |
| Sum types | `std::variant` | `enum` + exhaustive `match` | **none**: interfaces + type switches, or `iota` constants. No exhaustiveness check |
| Null | `nullptr`, `std::optional` | `Option<T>` | `nil` for pointers, slices, maps, channels, funcs, interfaces |
| Immutability | `const` | immutable by default | only compile-time `const` for numbers/strings. No read-only references |
| Constructors | constructors | `fn new()` by convention | `NewX()` by convention, **and every type has a usable zero value** |

### Zero values

Every Go variable starts at its type's zero value (`0`, `""`, `nil`,
`false`, a struct of zero values). Good Go types are designed so the zero
value is ready to use: `var mu sync.Mutex`, `var buf bytes.Buffer`,
`var wg sync.WaitGroup` all work without initialisation. This replaces
default constructors.

### The `nil` interface gotcha

An interface value is a pair (type, pointer). It is `nil` only if **both**
are nil:

```go
func find() error {
    var e *MyError = nil
    return e            // returns (type=*MyError, value=nil): NOT == nil!
}
if err := find(); err != nil { /* always taken */ }
```

C++ and Rust don't have this trap. Rule: return a literal `nil` for "no error".

## Errors

| | C++ | Rust | Go |
|---|---|---|---|
| Normal errors | exceptions or error codes | `Result<T, E>` + `?` | **values**: `func f() (T, error)`, checked with `if err != nil` |
| Adding context | nested exceptions | `.context()` (anyhow), error enums | `fmt.Errorf("open %s: %w", path, err)`: `%w` *wraps* |
| Matching | `catch (const T&)` | `match` on the enum | `errors.Is(err, fs.ErrNotExist)`, `errors.As(err, &target)` (walk the wrap chain) |
| Bugs | `abort`, UB | `panic!` | `panic`; `recover` in a deferred function can stop it (used at boundaries, like an HTTP server per request) |
| Forgetting to check | silent | compile warning (`#[must_use]`) | compiles; `go vet`/`staticcheck`/`errcheck` catch some |

`if err != nil { return ..., err }` is verbose, deliberately: the error
path is visible in the code. The trade-off vs Rust's `?` is a recurring
theme in these projects.

## Concurrency

| | C++ | Rust | Go |
|---|---|---|---|
| Unit | `std::thread` (OS thread, ~8 MB stack) | `std::thread`, or async tasks | **goroutine**: `go f()`, starts with a ~2–8 KB stack that grows by copying |
| Scheduling | OS | OS, or the async runtime | Go runtime: M:N scheduler (G goroutines on M threads via P processors), work stealing, preemptive |
| Blocking I/O | blocks the thread | blocks the thread; in async code it blocks the runtime (`spawn_blocking`) | **just block**: the runtime parks the goroutine (network: epoll; syscalls: hands the P to another thread) |
| Communication | mutexes, condition variables | `Mutex<T>`, channels, `Send`/`Sync` | channels (`chan T`), `select`, and the `sync` package. "Share memory by communicating" |
| Data race | UB | compile error | run-time bug; detected by `-race` when it happens in a test |
| Cancellation | `std::stop_token` (C++20) | drop the future, `CancellationToken` | `context.Context`, passed as the first argument everywhere |

Go has **no async/await and no function colouring**. Every function can
block; the runtime makes blocking cheap. In Rust you choose between
threads and async and the two worlds need bridges; in Go there is only
one world.

### Go is *not* memory-safe under data races

Slices (pointer, len, cap) and interfaces (type, pointer) are multi-word
values. A race between two goroutines writing one can tear it: one
goroutine sees the new pointer with the old length. That's an
out-of-bounds access without a bounds check failing. In practice it's rare,
but it means **"no data races" is a correctness requirement in Go too**:
the language just doesn't prove it for you. Run tests with `-race`.

## Unsafe and C interop

| | C++ | Rust | Go |
|---|---|---|---|
| Escape hatch | everything | `unsafe {}` blocks | the `unsafe` package (`unsafe.Pointer`, `unsafe.Slice`, `unsafe.Sizeof`) |
| Calling C | native | `extern "C"` (zero cost) | **cgo**: works, but each call costs ~tens of ns and complicates builds. Pure-Go code prefers `syscall`/`golang.org/x/sys` |
| System calls | libc | libc crate | `syscall` / `golang.org/x/sys/unix`: direct syscalls, no libc needed |

## What to expect

You will write less code than in C++ or Rust, compile in seconds, and get
a lot from the standard library (`net`, `net/http`, `encoding/*`,
`crypto/*`, `os/exec`, `testing`). You will give up deterministic
destruction, sum types, immutability and the borrow checker's guarantees.
The projects in this repo show where each trade-off matters.
