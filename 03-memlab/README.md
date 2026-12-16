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
go run ./03-memlab/cmd/gcdemo                     # GC cost; try GOGC=400, GOMEMLIMIT=1GiB, GODEBUG=gctrace=1
```

| Step | Package | What it covers |
|------|---------|----------------|
| 3a | `layout`, `escape` | struct padding, sizes of built-in types, false sharing, escape analysis, allocation tests, string building, slice aliasing/growth/retention |
| 3b | `cmd/gcdemo`, `pool`, `weakcache` | how the GC works, `GOGC` and `GOMEMLIMIT` measured, `gctrace`, `runtime/metrics`, `sync.Pool` semantics, weak pointers, cleanups vs finalizers |
| 3c | `arena` | pointer-free data and GC scan cost, a generational slab allocator, `mmap` off-heap memory, `unsafe.Slice`, `checkptr`, crash tests in a subprocess |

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

---

## Step 3b: the garbage collector, measured

### How Go's GC works, in one paragraph

Go uses a **concurrent, non-moving, tri-colour mark-and-sweep** collector.
A cycle starts with a stop-the-world (STW) pause of microseconds, then
**marks** reachable objects *while your goroutines keep running*: GC
workers use 25% of the CPUs, and goroutines that allocate quickly are
made to help ("mark assist"). A write barrier keeps the marking
consistent while pointers change. Another microsecond pause ends the
mark phase, and unmarked memory is swept lazily. There is **no
compaction** (objects never move, so `unsafe.Pointer` values stay valid)
and **no generations** (every cycle marks the whole live heap). That's the
opposite trade-off from Java's and .NET's collectors: very short pauses
and a simple runtime, paid for with more CPU per byte collected.

A line of `GODEBUG=gctrace=1 bin/gcdemo`:

```text
gc 7 @0.307s 4%: 0.023+13+0.012 ms clock, ..., 693->724->322 MB, 814 MB goal, 16 P
     │       │    │      │   │                    │    │    │      └ next cycle starts at this heap size
     │       │    │      │   └ STW pause 2 (mark termination): 12 µs
     │       │    │      └ concurrent mark: 13 ms (the program keeps running)
     │       │    └ STW pause 1: 23 µs
     │       └ 4% of CPU spent in GC since the start
     └ 7th cycle             heap at start -> at end of mark -> live after mark
```

### When does a cycle start? `GOGC` and `GOMEMLIMIT`

- **`GOGC=100`** (default): start the next cycle when the heap has grown
  100% beyond the live heap of the last cycle. With 300 MB live, the
  goal is ~600 MB. Lower means less memory and more GC CPU; higher means
  the opposite. `GOGC=off` disables it.
- **`GOMEMLIMIT=1GiB`** (Go 1.19): a soft limit on total memory. As the
  heap approaches it, the GC runs more often, whatever `GOGC` says. With
  `GOGC=off GOMEMLIMIT=X`, the GC runs **only** when needed to stay under X,
  which is ideal for containers with a known memory limit.
- Both can be set at run time: `debug.SetGCPercent`, `debug.SetMemoryLimit`.

`gcdemo` keeps 256 MiB of live nodes (4M × 64 B, each with a pointer, held
in a `[]*node`) and allocates 8 GiB of 4 KiB garbage on top. 16 cores:

| Setting | GC cycles | CPU (user) | GC share of CPU | Peak RSS | Wall time |
|---------|-----------|------------|-----------------|----------|-----------|
| `GOGC=50` | 52 | 10.8 s | 82% | 545 MB | 1.48 s |
| `GOGC=100` | 27 | 6.1 s | 75% | 714 MB | 1.08 s |
| `GOGC=200` | 14 | 3.8 s | 63% | 1,011 MB | 1.06 s |
| `GOGC=400` | 7 | **2.3 s** | 47% | 1,710 MB | 1.01 s |
| `GOGC=off GOMEMLIMIT=1GiB` | 16 | 4.0 s | 64% | **918 MB** (under the limit) | 1.04 s |
| `GOGC=100 GOMEMLIMIT=320MiB` | **260** | **48.3 s** | 88% | 320 MB | **5.36 s** |

What this shows:

1. **`GOGC` is a memory-for-CPU dial.** From 50 to 400, GC CPU drops 4.7x
   and memory grows 3.1x.
2. **Wall time barely changes.** The marking runs on otherwise idle cores.
   On a busy server those cores aren't idle, and the CPU column is what
   you pay for.
3. **A memory limit just above the live heap is a death spiral.** 300 MB
   are live, so with a 320 MiB limit the GC runs almost continuously: 260
   cycles, 48 s of CPU, 5x slower. Go's GC CPU limiter stops it from
   hanging completely, but the limit must leave headroom.
4. **Measuring memory is subtle.** The first version of `gcdemo` reported
   185 MB peak RSS for a 256 MiB heap. The nodes were all zero, fresh OS
   memory is already zero, so the allocator never wrote to it, the pages
   were never faulted in, and RSS didn't count them. Each node now gets a
   non-zero byte.

Also try `-shape list`: the same nodes as a linked list. It's slower and
behaves differently, because one GC worker has to chase the pointers one
by one. Step 3c is about that.

### `sync.Pool`: a per-CPU cache that the GC empties

`BenchmarkBuffers`, 64 KiB scratch buffers, 16 goroutines in parallel
(`b.RunParallel`), with a custom metric (`b.ReportMetric`):

| Approach | Per buffer | GC cycles per million buffers |
|----------|-----------|-------------------------------|
| `make` each time | 6,641 ns | 21,364 |
| channel free list (`chan *[]byte`) | 57 ns | 0 |
| `sync.Pool` | **1.6 ns** | 0 |

- The channel pool is a single lock that every core fights over.
  `sync.Pool` keeps a **private slot and a lock-free queue per P**
  (logical CPU), so the common case touches no shared memory at all.
- **Two surprises while writing the tests:**
  1. The first `alloc` benchmark measured **0 allocations**. The compiler
     inlined `Alloc`, saw that the 64 KiB buffer never escaped, and put it
     on the stack (3a's escape analysis). `Alloc` is now `//go:noinline`,
     modelling a buffer that really escapes.
  2. `TestPoolIsClearedByTheGC` failed with "object lost after one GC".
     `runtime.GC()` had resumed the goroutine on a different P, which
     couldn't see the first P's private slot. The test now pins
     `GOMAXPROCS(1)`.
- **The GC empties the pool.** An object survives one GC in a "victim"
  cache and is dropped at the second. That's the point: an idle service
  gives the memory back. Don't use a pool for objects that must persist
  (connections), and always reset pooled objects before reuse.
- Under `-race`, `sync.Pool` **randomly drops a quarter of `Put`s**, to
  break code that wrongly depends on getting its own object back. The
  GC test has `//go:build !race` for that reason: a *build constraint*,
  Go's equivalent of `#[cfg(...)]` / `#ifdef`.

### Weak pointers and cleanups

`weakcache.Cache[K, V]` maps keys to `weak.Pointer[V]` (Go 1.24). A weak
pointer doesn't keep its target alive. `wp.Value()` returns the pointer if
the object still exists, and `nil` after the GC has freed it.

```go
c.m[key] = weak.Make(v)
runtime.AddCleanup(v, func(e entry[K, V]) {   // runs after v is freed
    if c.m[e.key] == e.wp { delete(c.m, e.key) }
}, entry[K, V]{key, wp})
```

The tests show both sides. 100 × 1 MiB values with no other references:
the entries disappear and the heap doesn't grow
(`TestUnreferencedValuesAreFreedAndForgotten`). The same in a normal map
retains ≥ 90 MiB (`TestStrongMapKeepsEverything`).

Rules, each learned from a test:

- **The cleanup must not reference the object.** If it did, the object
  would always be reachable and never freed. Experiment: add `_ = v` in
  the closure. Recent Go catches it at run time:
  `panic: runtime.AddCleanup: cleanup function closes over ptr, cleanup will never run`.
- **Re-check before deleting.** The key may have been `Put` again with a
  new value; weak pointers compare equal only if they come from the same
  pointer (`TestReplacedKeyKeepsTheNewValue`).
- **Cleanups run later, on another goroutine.** Tests have to call
  `runtime.GC()` and poll (`eventually`). Nothing is deterministic, unlike
  a C++ destructor or Rust's `Drop`.
- **Prefer `AddCleanup` over `SetFinalizer`.** A finalizer receives the
  object (and may resurrect it), so the runtime never runs finalizers on
  objects in a **reference cycle**. `TestFinalizerCycleLeaksButCleanupDoesNot`
  shows the finalizer on `a ↔ b` never runs, while the cleanup on `c ↔ d`
  does.
- **Unsigned subtraction wraps silently.** One test printed "heap grew by
  17592186044415 MiB": the heap had *shrunk*, and `uint64` subtraction
  wrapped around. Go never traps on integer overflow (like C++ unsigned
  types; Rust panics in debug builds). Heap deltas are now `int64`.

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Freeing | `delete` / RAII destructors, deterministic | `Drop`, deterministic | GC: concurrent mark-sweep, non-moving, non-generational |
| Pause times | none (but `free` costs, and fragmentation) | none | ~10–100 µs STW per cycle, plus concurrent CPU |
| Tuning | allocator choice (jemalloc, mimalloc), arenas | same | `GOGC`, `GOMEMLIMIT` |
| Object pools | hand-written, `std::pmr` | crates (`object-pool`), or reuse a `Vec` | `sync.Pool`: per-CPU, emptied by the GC |
| Weak references | `std::weak_ptr` (with `shared_ptr`) | `Weak<T>` (with `Rc`/`Arc`) | `weak.Pointer[T]` on any heap object |
| Run code at free | destructor | `Drop` | `runtime.AddCleanup` (asynchronous, not guaranteed at exit) |
| Integer overflow | UB (signed), wraps (unsigned) | panics in debug, wraps in release | always wraps, silently |

### Exercises (3b)

4. Run `gcdemo -shape list` with each `GOGC` value. Why do GC cycles go
   *down* and wall time go *up* compared with `-shape slice`?
5. Find the `GOMEMLIMIT` for `gcdemo` where wall time doubles. How much
   headroom above the live heap is that?
6. Make the weak cache **build** missing values (`GetOrCreate(key,
   func() *V)`) without two goroutines building the same value at once.
   (Hint: `golang.org/x/sync/singleflight` or a per-key `sync.Once`.)

---

## Step 3c: managing memory yourself

When the GC's cost matters (huge heaps, latency-sensitive services), Go
programs use three techniques, all in package `arena`.

### 1. Pointer-free data: the GC never looks inside

```go
type PtrNode struct { Left, Right *PtrNode; Key int64 }   // 24 B, 2 pointers to follow
type IdxNode struct { Left, Right int32;    Key int64 }   // 16 B, no pointers
type IdxTree struct { Nodes []IdxNode; Root int32 }       // all nodes in one slice
```

The allocator puts objects that contain no pointers into **noscan**
spans. During marking, the GC marks the `[]IdxNode` itself as live and
never reads its contents. A 4M-node tree (`BenchmarkGCWithLiveTree`,
`BenchmarkBuild`):

| | One full GC cycle with the tree alive | Build | Allocations | Bytes |
|---|---|---|---|---|
| Pointer tree | 11.1 ms | 73 ms | 4,194,304 | 96 MiB |
| Index tree | **0.23 ms** (48x faster) | **20 ms** | 2 | 64 MiB |

This is why high-performance Go code (caches like BigCache and
FreeCache, VictoriaMetrics, game servers) stores data as **indexes into
big slices** or as **byte slices** instead of pointer graphs. It's the
same "arena + indexes" pattern Rust programmers use to sidestep the
borrow checker for graphs. In Go the motivation is the GC rather than
ownership, but the code looks the same.

### 2. A slab with generational handles

`Slab[T]` stores values in one slice, reuses freed slots, and hands out
`Handle{index, gen}` instead of pointers. Each `Free` bumps the slot's
generation, so a stale handle is **detected**:

```go
a := s.Alloc("a")
s.Free(a)
c := s.Alloc("c")    // same slot, gen 1
s.Get(a)             // ("", false): use-after-free caught, not "c"
```

That's Rust's `slotmap` and game-engine entity systems. Two Go-specific
details, each with a test:

- **`Free` zeroes the slot.** Otherwise the slab keeps whatever the
  freed value pointed to alive, a classic Go leak in hand-written pools.
  `TestFreeReleasesReferencedMemory` watches a 1 MiB value through a
  `weak.Pointer` (3b) and checks that the GC really frees it.
- **`Get` returns a copy, not a `*T`.** A pointer into a slice silently
  goes **stale** when `append` reallocates. `TestPointerIntoGrowingSliceGoesStale`:
  `p := &s[0]; s = append(s, 2); *p = 42` writes the *old* array, which
  the GC keeps alive for `p`, and the write is lost. In C++ that's a
  dangling pointer (UB); in Rust it doesn't compile (`s.push` while `p`
  borrows `s`); in Go it's memory-safe but wrong.

### 3. Off-heap memory: `mmap` + `unsafe`

```go
mem, _ := syscall.Mmap(-1, 0, n*8, PROT_READ|PROT_WRITE, MAP_ANON|MAP_PRIVATE)
words := unsafe.Slice((*uint64)(unsafe.Pointer(&mem[0])), n)   // reinterpret_cast
...
syscall.Munmap(mem)                                            // manual free
```

`TestOffHeapIsInvisibleToTheGCAndLazy` maps 256 MiB and checks two
operating-system facts:

```text
after touching every page: RSS +256 MiB, Go heap +8 KiB
```

- **The Go heap doesn't see it.** The GC never scans it and `GOGC` doesn't
  count it. Big caches and storage engines put data here so that GC cost
  doesn't grow with data size.
- **Linux allocates lazily.** Right after `mmap`, RSS hasn't grown. Each
  page gets physical memory on its first write (a page fault).

The cost is that **you are writing C again**:

- **Use after free kills the process.** `TestUseAfterFreeCrashes` re-runs
  its own test binary as a child (`exec.Command(os.Args[0], "-test.run=...")`,
  the standard Go trick for testing crashes) which writes after
  `Munmap`:

  ```text
  child: unexpected fault address 0x7955f0815000
  ```

  It's a fatal signal, not a panic, so `recover` can't catch it.
- **Never store Go pointers off-heap.** The GC can't see them, so it frees
  what they point to.
- **`unsafe.Pointer` conversions have rules**, and `checkptr` (on
  automatically with `-race`) enforces some of them at run time.
  Experiment: claim a 10-element slice is a 100-element array:

  ```go
  small := make([]uint64, 10)
  big := (*[100]uint64)(unsafe.Pointer(&small[0]))
  ```

  ```text
  go test        → passes (silently wrong)
  go test -race  → fatal error: checkptr: converted pointer straddles multiple allocations
  ```

  That's the closest Go gets to Miri (learning_rust step 7). Another reason
  `make` always runs `-race`.

### Where Go ends up between C++ and Rust

| | C++ | Rust | Go |
|---|---|---|---|
| Arena + indexes | common for performance | common, to model graphs without fighting borrows | common, to cut GC scan cost |
| Generational handles | entity systems, by hand | `slotmap`, `generational-arena` crates | by hand (`Slab[T]`, ~80 lines with generics) |
| Raw memory | `mmap`, `new char[]`, placement new | `unsafe`, `std::alloc`, `memmap2` | `syscall.Mmap` + `unsafe.Slice`; `unsafe` package only |
| Checking unsafe code | ASan, UBSan, Valgrind | **Miri** (learning_rust step 7) | `checkptr` (with `-race`); much less thorough than Miri |
| Use-after-free | UB, maybe silent | impossible in safe code; UB in `unsafe` | impossible on the Go heap; SIGSEGV off-heap |

### Exercises (3c)

7. Store the index tree's nodes in an `OffHeap` instead of a slice. Does
   the GC benchmark change? (It shouldn't much. Why not?)
8. Add `Slab.All() iter.Seq2[Handle, T]` (Go 1.23 range-over-func) so
   callers can write `for h, v := range s.All()`.
9. Write a string interner that stores all strings in one big `[]byte`
   and returns `uint32` offsets. Compare GC time against a
   `map[string]string` with 10M entries. Then compare with the standard
   `unique` package (`unique.Make`).
