# Project 3: `memlab`, memory management in Go

Go has a garbage collector, but "the GC handles it" is where most Go
performance problems start. This project is a set of small, measured
experiments, each pinned down by a test or benchmark, so you can see
what memory looks like in Go and how it compares to C++ (manual, RAII)
and Rust (ownership).

```sh
go test -v ./03-memlab/...                        # every claim below is a test
go test -run '^$' -bench . -benchmem ./03-memlab/... # the numbers
go build -gcflags=-m ./03-memlab/escape           # the compiler's escape decisions
```

| Step | Package | What it covers |
|------|---------|----------------|
| 3a | `layout`, `escape` | struct padding, sizes of built-in types, false sharing, escape analysis, allocation tests, string building, slice aliasing/growth/retention |

## Architecture: where a Go value lives

```text
 goroutine stack (starts at a few KB, grows by copying)     heap (managed by the GC)
 ┌──────────────────────────────┐                      ┌───────────────────────────────┐
 │ locals that don't escape     │   pointer            │ values that escape:           │
 │ function args, results       │ ──────────────────►  │  &local returned, closures,   │
 │ small fixed-size arrays      │                      │  interface boxing, make(n)    │
 │ freed on return: no GC cost  │                      │ freed when unreachable: GC    │
 └──────────────────────────────┘                      └───────────────────────────────┘
        decided at compile time by escape analysis (go build -gcflags=-m)
```

---

## Step 3a: layout and escape analysis

### Struct layout: Go doesn't reorder fields

```go
type Padded struct { A bool; B int64; C bool; D int32; E bool } // 32 bytes
type Packed struct { B int64; D int32; A, C, E bool }           // 16 bytes
```

```text
Padded: |A|· · · · · · ·|B B B B B B B B|C|· · ·|D D D D|E|· · · · · · ·|   32 bytes, 13 of padding
Packed: |B B B B B B B B|D D D D|A|C|E|·|                                   16 bytes, 1 of padding
```

Each field is aligned to its size, as in C/C++. **Go never reorders
fields**, so the order you write is the layout you get. Rust *does*
reorder by default (a `struct` with these fields is 16 bytes either way)
unless you ask for `#[repr(C)]`. `TestSizes` checks the sizes with
`unsafe.Sizeof`/`Offsetof`/`Alignof`. Those are compile-time constants
and don't make the code unsafe. (The `fieldalignment` analyzer in
`golang.org/x/tools` finds structs that could be smaller.)

Does it matter? Summing 4M elements (`BenchmarkSum`), far bigger than the
cache:

| Layout | Time | |
|--------|------|---|
| `Padded` (32 B) | 8.2 ms | 128 MiB to stream |
| `Packed` (16 B) | **5.0 ms** | 64 MiB: 1.6x faster |

Sizes of the built-in types (`TestSizes`), which explain most of Go's
performance model:

| Type | Size | What it is |
|------|------|------------|
| `string` | 16 | pointer + length (immutable bytes) |
| `[]T` | 24 | pointer + length + capacity |
| `any` / interface | 16 | type pointer + data pointer |
| `map`, `chan`, `func` | 8 | a pointer to a runtime structure |
| `struct{}` | 0 | used for sets (`map[K]struct{}`) and signals (`chan struct{}`) |

### False sharing

```go
type Counters struct { A, B atomic.Int64 }   // A and B share one 64-byte cache line
type PaddedCounters struct {
    A atomic.Int64; _ [56]byte               // B starts on the next line
    B atomic.Int64; _ [56]byte
}
```

Two goroutines, each incrementing **its own** counter 1M times
(`BenchmarkFalseSharing`):

| | Time |
|---|---|
| Same cache line | 17 ms |
| Padded to separate lines | **4.6 ms** (3.7x faster) |

The cores don't share any *data*, but they share a *cache line*, which
bounces between their L1 caches on every write. The padding
fix is the same in every language: C++ uses `alignas(64)` /
`std::hardware_destructive_interference_size`, Rust uses
`#[repr(align(64))]` or `crossbeam::CachePadded`, and Go uses a blank
`_ [56]byte` field (there's no alignment attribute).

### Escape analysis: the compiler chooses stack or heap

`go build -gcflags=-m ./03-memlab/escape` prints the compiler's decisions:

```text
escape.go:39:2:   moved to heap: p                      ← ByPointer: return &p
escape.go:63:9:   n escapes to heap                     ← ToInterface: Sink = n (boxing)
escape.go:70:13:  make([]byte, 1024) does not escape    ← FixedBuffer: on the stack
escape.go:81:13:  make([]byte, n) does not escape       ← DynamicBuffer: see below
escape.go:88:2:   moved to heap: count                  ← Counter: captured by a returned closure
escape.go:89:9:   func literal escapes to heap
escape.go:123:32: x escapes to heap                     ← Sprintf: ...any arguments box their values
escape.go:129:18: string(key) does not escape           ← m[string(b)]: no allocation
```

Returning `&local` is **correct Go**. The compiler sees that `p` outlives
the call and allocates it on the heap. In C++ it's a dangling pointer, and in
Rust it doesn't compile (`returns a reference to data owned by the current
function`). Go makes it safe by making it cost an allocation.

`testing.AllocsPerRun` turns each decision into a **test that fails if a
change adds an allocation** (`TestAllocations`):

| Function | Allocations | Why |
|----------|-------------|-----|
| `ByValue` (returns `Point`) | 0 | result in registers |
| `ByPointer` (returns `*Point`) | 1 | `p` moved to heap |
| `SumLocal` (`&p` used locally) | 0 | the pointer never leaves |
| `ToInterface(1000)` | 1 | an interface holds a *pointer* to its value: boxing |
| `ToInterface(7)` | 0 | values 0–255 come from a static table |
| `make([]byte, 1024)` | 0 | constant size: stack |
| `make([]byte, n)`, n = 32 | 0 | since Go 1.25: a 32-byte stack buffer is used when `n` fits |
| `make([]byte, n)`, n = 1024 | 1 | doesn't fit: heap |
| `s += part`, 9 parts | 8 | a new string per step |
| `strings.Builder` + `Grow` | 1 | one buffer, handed over by `String()` without a copy |
| `m[string(b)]` | 0 | the compiler recognises the lookup pattern |

The `make([]byte, n)` rows held a surprise: `-m` says "does not escape"
for both sizes, but only the small one avoids the heap. "Does it escape"
and "is it heap-allocated" are separate questions. The test is the ground
truth, not the compiler's message.

Costs (`go test -bench . -benchmem ./03-memlab/escape`):

| Benchmark | Time | Allocs |
|-----------|------|--------|
| return by value | 0.9 ns | 0 |
| return by pointer | 9.4 ns | 1 (16 B) |
| `+=` 200 parts | 14.5 µs | 199 (84 KB) |
| `strings.Builder` 200 parts | **0.7 µs** | 1 |
| `fmt.Sprintf("(%d,%d)")` | 69 ns | 1 |

An allocation costs ~10 ns *plus* later GC work, so in hot paths it's the
thing to count. Inlining matters too: these functions are
`//go:noinline` so each is analysed alone. Once a small function is inlined
into its caller, a pointer that escaped the callee often doesn't escape
the caller, and the allocation disappears.

### Slices: shared arrays, growth, retention

A slice is `{ptr, len, cap}` pointing into an array, and slicing copies
only the header. Three consequences, each a test in `slices_test.go`:

**1. `append` can overwrite someone else's data.**

```go
a := []int{1, 2, 3, 4}
b := a[:2]          // len 2, cap 4
b = append(b, 99)   // fits in the capacity: writes a[2] = 99!
c := a[:2:2]        // full slice expression: cap 2
c = append(c, 99)   // doesn't fit: copies to a new array; a untouched
```

This is well-defined in Go, and silent. In Rust it's impossible (a slice
can't grow, and a `Vec` can't be mutated while borrowed). In C++ the
equivalent (a `span` into a `vector`) is undefined behaviour when written
past its end. Pass `s[lo:hi:hi]` when the callee might append.

**2. Growth.** Measured capacities when appending ints one at a time:

```text
[0 4 8 16 32 64 128 256 512 848 1280 1792]
```

I expected `1 2 4 8 ...` and the first version of the test failed. The
first allocation is rounded up to 32 bytes (4 ints). After 256 elements
the factor shrinks towards 1.25x, and every size is rounded up to the
allocator's size classes (512 → 848, not 640). Every growth copies the
slice, so use `make([]T, 0, n)` when `n` is known.

**3. A sub-slice keeps the whole array alive.**

```go
headers = append(headers, buf[:16])               // keeps all of buf (1 MiB) alive
headers = append(headers, slices.Clone(buf[:16])) // keeps 16 bytes
```

`TestSubsliceRetainsTheWholeArray`: 50 × "the first 16 bytes" of a 1 MiB
buffer retains **51,171 KiB** as sub-slices and **7 KiB** cloned. The GC
can't free part of an array. This is the most common "memory leak" in
garbage-collected Go. C++ (`string_view`) and Rust (`&[u8]`) have the same
effect while the borrow lives, but there the borrow's lifetime is visible
in the code.

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Stack or heap | you choose (`T x;` vs `new`/`make_unique`) | you choose (`T` vs `Box<T>`) | **the compiler chooses** (escape analysis) |
| Returning `&local` | dangling pointer (UB) | compile error | fine: moved to the heap |
| Field order | as written | **reordered** unless `#[repr(C)]` | as written |
| Testing "no allocations" | custom allocator hooks | custom global allocator (learning_rust 7a) | `testing.AllocsPerRun`, `-benchmem` |
| Strings | `std::string` (mutable, SSO) | `String` (owned) / `&str` | immutable `string` (16 B header); `[]byte` for mutable |
| Sub-slice aliasing | `span`/`string_view`: dangle if the owner dies | borrow-checked | always valid, but may retain or overwrite the array |

### Exercises

1. Run `go build -gcflags='-m -m' ./03-memlab/escape` (two `-m`s) and
   read *why* each value escapes. Then remove a `//go:noinline` and call
   the function from a test: does the allocation disappear?
2. Make `BenchmarkFalseSharing` use 8 goroutines on 8 adjacent counters
   (`[8]atomic.Int64`). How bad does it get?
3. Write a `func Fields(s string) []string` that allocates exactly once
   (count the fields first). Prove it with `AllocsPerRun`.
