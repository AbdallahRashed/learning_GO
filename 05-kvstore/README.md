# Project 5: `kvstore`, the same database in Go and in Rust

A log-structured key-value store in the Bitcask style, the **same design
and the same on-disk format** as `kvs` in
[learning_rust](https://github.com/AbdallahRashed/learning_rust) (step 8).
Projects 1–4 compared the languages on different problems. Here the
problem is held constant, so every difference you see is a language
difference.

```sh
go run ./05-kvstore/cmd/kv set greeting hello
go run ./05-kvstore/cmd/kv get greeting           # hello
go run ./05-kvstore/cmd/kv stats                  # {"keys": 1, "log_bytes": 50, "stale_bytes": 25, ...}
go run ./05-kvstore/cmd/kv compact
go run ./05-kvstore/cmd/kvserver -addr 127.0.0.1:4000 &
curl -X PUT --data-binary hello 127.0.0.1:4000/keys/greeting
curl 127.0.0.1:4000/keys/greeting
GOMAXPROCS=1 go run ./05-kvstore/cmd/kvlatency    # the spawn_blocking experiment, in Go
```

Those numbers (50 and 25) are identical to the Rust `kvs` demo for the
same commands: same format, same bytes.

| Step | Commit | What it adds | Rust counterpart |
|------|--------|--------------|------------------|
| 5a | format, engine, recovery | `encoding/binary`, `hash/crc32`, `io.ReadFull`, `ReadAt`, sentinel and wrapped errors, torn-tail repair, crash at every byte, **native fuzzing** | 8a + 8b |
| 5b | segments, compaction, concurrency | `sync.RWMutex` + writer `Mutex`, lock order, crash-safe compaction, `errors.Join`, `maps`/`slices`, `b.RunParallel` + `-cpu`, **reading and writing Rust's files** | 8c |
| 5c | HTTP API | `net/http` routing with wildcards, `MaxBytesReader`, status mapping, server timeouts, the `Shutdown` gotcha, **why Go needs no `spawn_blocking`** (measured) | 8d |

## Architecture

```text
 index map[string]valuePos (RAM)            data.log (disk, append-only)
 "a" → value @ 47, len 5 ───┐               0:  set a = "hello"     (stale)
 "b" → value @ 31, len 3 ───┼─────────────► 18: set b = "xyz"
                            └─────────────► 34: set a = "world"
                                            52: remove c (tombstone, stale)

 record = crc32 | key_len | value_len (0xFFFFFFFF = tombstone) | key | value   (little-endian)
 Set/Remove: append one record (O_APPEND), optional fsync
 Get: one map lookup + one pread (File.ReadAt)
 Open: replay the log; a bad tail is a crash (cut it off), a bad middle is corruption (error)

 since 5b: segments 0000000002.log (sealed) 0000000003.log (active), the same names as Rust's kvs
   Store ── writeMu sync.Mutex    one writer: Set, Remove, Compact            (lock order: writeMu → mu)
         └─ mu      sync.RWMutex  index + map[gen]*os.File: Get holds RLock across its pread
```

---

## Step 5a: format, engine, crash recovery, fuzzing

This step covers what took Rust's `kvs` two steps (8a and 8b), because most
of the reasoning carries over. The interesting parts are where Go does
it differently.

### The record format in Go

```go
dst = binary.LittleEndian.AppendUint32(dst, uint32(len(r.key)))   // Go 1.19 append API
...
binary.LittleEndian.PutUint32(dst[start:], crc32.ChecksumIEEE(dst[start+4:]))
```

| | Rust `kvs` | Go `kvstore` |
|---|---|---|
| CRC-32 | own table, built by a `const fn` at compile time | `hash/crc32` from the standard library (uses the CPU's CLMUL instructions on amd64). Same check value `0xCBF43926` (`TestCRCMatchesTheRustImplementation`) |
| Endianness | `u32::to_le_bytes` | `binary.LittleEndian.AppendUint32` |
| "Clean EOF" vs "torn record" | `read_exact` can't tell them apart, so kvs wrote its own `read_full` | **`io.ReadFull` already does**: `io.EOF` if it read nothing, `io.ErrUnexpectedEOF` if it read part |
| Decode errors | `enum DecodeError { Truncated, BadChecksum, BadLength(u32), Io(..) }` | sentinel values `ErrTruncated`, `ErrBadChecksum`, `ErrBadLength`, checked with `errors.Is` |
| Error with context | `KvError::Corrupt { path, offset, reason }` | `*CorruptError{Path, Offset, Err}` with an `Unwrap` method, so `errors.Is(err, ErrBadChecksum)` *and* `errors.As(err, &ce)` both work |

Key and value are decoded into **one** allocation and split with full
slice expressions (`buf[:klen:klen]`), so appending to the key can't
overwrite the value (3a's aliasing lesson).

**A test bound I got wrong:** `TestHugeLengthIsRejectedBeforeAllocating`
first asserted at most 1 allocation for a header claiming a 2 GiB key,
and measured 2. Neither was the 2 GiB: one is the test's `bytes.Reader`,
and the other is the 12-byte header array, which escapes to the heap
because it's passed to an interface method (`io.Reader.Read`): the
compiler can't see what the reader will do with it. The test now checks
bytes allocated (< 1 KiB per call), which is the actual claim.

### Concurrency from day one: Go has no `&mut`

Rust's `kvs` 8a had `set(&mut self)` and `get(&self)`: the compiler
guaranteed one writer, and the store needed no lock at all until it was
shared across threads in 8c. Go can't express that. Any goroutine with a
`*Store` can call any method at any time, so even the first version takes
a `sync.Mutex` in every method. The `Remove` check-and-append happens
under one lock, which avoids the TOCTOU race that Rust's 8c demonstrated.

### Recovery: the same rules, the same numbers

| What's at the tail | Action | Test |
|--------------------|--------|------|
| a partial record (`ErrTruncated`) | cut off | `TestTornTailsAreRepaired/partial_record` |
| zeros (blocks never written) | cut off | `.../zeros_(unwritten_blocks)` |
| the last record with a bad checksum | cut off | `.../last_record_bad_checksum` |
| a bad record **followed by data** | `*CorruptError` | `TestBadRecordFollowedByDataIsCorruption` |

`TestCrashAtEveryByte` is a port of the Rust test: 40 operations, then the
log cut at **every byte**. Each prefix must open, equal the state after
the last complete operation, and report exactly the bytes cut off.
`TestStaleBytesMatchTheRustImplementation` and
`TestCorruptionInTheMiddleIsReportedWithItsOffset` use the Rust tests'
exact numbers (43 stale bytes, offset 18), and they hold.

Durability (`BenchmarkSet`, ext4 on NVMe, 100-byte values):

| | Go | Rust `kvs` (8b) |
|---|---|---|
| `Options{Sync: false}` (write only) | 1.5 µs | 1.9 µs |
| `Options{Sync: true}` (fsync per write) | 499 µs | 510 µs |

At this level both are just thin layers over `write(2)` and `fsync(2)`.

### Native fuzzing: Go's built-in proptest

```go
func FuzzStoreModel(f *testing.F) {
    f.Add([]byte{0, 1, 3, 0, 2, 0, 3, 1, 0})          // seed inputs
    f.Fuzz(func(t *testing.T, program []byte) {
        // every 3 bytes = one op: set / remove / reopen, on the Store and on a map
    })
}
```

- `go test` runs only the seeds and the saved failures in
  `testdata/fuzz/`, so it's fast and deterministic.
- `go test -fuzz=FuzzStoreModel` mutates inputs, guided by **code
  coverage**, until stopped. 30 s ran 64,000 store programs, and 20 s of
  `FuzzReadRecord` ran 4.3 million decoder inputs, with no failures.
- `FuzzReadRecord`'s property: arbitrary bytes never panic, and anything
  accepted re-encodes to exactly the bytes read.

**Experiment:** make `replay` skip tombstones (the same bug as the Rust
proptest experiment). Plain `go test` still **passes**: no seed contains
"remove, then reopen". With fuzzing:

```text
$ go test -run '^$' -fuzz=FuzzStoreModel ./05-kvstore
fuzz: elapsed: 0s, gathering baseline coverage: 14/69 completed
    fuzz_test.go:74: op 2: 1 keys, model has 0
    Failing input written to testdata/fuzz/FuzzStoreModel/ced35431e5113b86
$ cat testdata/fuzz/FuzzStoreModel/ced35431e5113b86
go test fuzz v1
[]byte("010110200")        ← '0','1','0' set · '1','1','0' remove · '2','0','0' reopen
```

That's set → remove → reopen, the same three-step case proptest shrank
to in Rust. It was found during "baseline coverage": the corpus from my
earlier 30 s run (kept in the Go build cache) already contained a program
that reaches it. The failing input is **committed** in `testdata/`, so
from now on plain `go test` checks it every time, a regression test written
by the fuzzer.

| | Rust (proptest) | Go (native fuzzing) |
|---|---|---|
| Input generation | `Strategy` combinators (typed: `Vec<Op>`) | raw bytes (or a few basic types) you decode yourself |
| Search | random + **shrinking** to a minimal case | **coverage-guided** mutation, then minimisation |
| Persisting failures | `proptest-regressions` file | `testdata/fuzz/<Target>/<hash>`, run by plain `go test` |
| Setup | a crate | built into `go test` (Go 1.18) |

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| Serialisation | `memcpy` of packed structs (endianness, padding, aliasing UB) | `to_le_bytes`, no reinterpretation in safe code | `encoding/binary`, no reinterpretation without `unsafe` |
| pread | `pread(2)` | `FileExt::read_exact_at` (Unix only) | `File.ReadAt` (portable; safe for concurrent use) |
| Readers vs writers | your discipline | `&self` / `&mut self` checked by the compiler | a `sync.Mutex` from the first version |
| Closing files | RAII | `Drop` | `Close()` by hand; forgotten files are closed only if the GC collects the `*os.File` |
| Property testing | RapidCheck, libFuzzer | proptest, `cargo fuzz` | `testing.F`, built in |

### Exercises

1. Port the Rust `kvs` test "every single bit flip is detected" to a
   **fuzz target** instead of a loop. Which one finds problems faster?
2. Add `Options.SyncEvery time.Duration` (group commit): a goroutine
   calls `Sync` periodically. Which writes can be lost now?
3. Write a log with Rust's `kvs` **8b** version (`data.log`) and open it
   with this step's Go store. It works because the format is the same.

---

## Step 5b: segments, compaction, concurrent reads

### Same design as Rust's 8c

- The log becomes **segments** named by generation (`0000000002.log`).
  Only the newest receives appends, and only its tail may be repaired.
  Damage in a sealed segment is a `*CorruptError`.
- **Compaction** (`Compact()`, or automatically once stale bytes reach
  `CompactionThreshold`, default 1 MiB) runs the same five crash-safe
  steps: fsync the active segment, write live values to g+1 and fsync,
  create g+2 and fsync the directory, swap, delete the old segments
  oldest first. The tests are ports of the Rust ones: a crash at every
  byte of the compacted segment, every state of the oldest-first
  deletion, and the "newest first would resurrect `k0`" demonstration.
- **Locks:** a `sync.Mutex` for the writer (`Set`, `Remove`, `Compact`)
  and a `sync.RWMutex` for the index and the open segment files. The lock
  order is always writer, then index, and `Remove` checks and appends
  under the writer lock (`TestConcurrentRemovesSucceedExactlyOnce`: 100
  rounds, 4 goroutines, exactly one success each, no duplicate
  tombstone).

### The one deliberate difference: holding the read lock across `pread`

Rust's `get` copies the position and an `Arc<File>` under the read lock,
**drops the lock**, then reads. The `Arc` keeps the file open even if
compaction removes it from the map. Go has no reference-counted file
handle. The nearest equivalent would be "never close replaced files and
let the GC's `os.File` cleanup close them eventually", which ties file
descriptors to GC timing. So `Get` **holds `RLock` during the `pread`**.
Reads still run in parallel with each other, and compaction's exclusive
swap simply waits for in-flight reads, after which it can close the old
files immediately.

**Experiment:** do it the Rust way without the `Arc` (copy the
`*os.File`, `RUnlock`, then `ReadAt`):

```text
concurrency_test.go:42: fixed = "", read .../0000000001.log: file already closed
```

2 of 20 runs failed: compaction closed the segment between the unlock and
the read. Note what *didn't* happen. Go's `os.File` returned a clean error
instead of reading a recycled file descriptor (which in C++ would silently
read whatever file now has that fd number). It's still a bug, but not
memory corruption.

### Parallel reads: `b.RunParallel` and `-cpu`

```sh
go test -run '^$' -bench ParallelGet -cpu 1,2,4,8,16 ./05-kvstore
```

`-cpu` reruns the benchmark with each `GOMAXPROCS`; `RunParallel` starts
that many goroutines. 10,000 keys of 100 bytes, all in the page cache,
i7-11850H:

| Goroutines / threads | Go (`RWMutex`, lock held across pread) | Rust `kvs` (`RwLock`, lock released before pread) |
|---|---|---|
| 1 | 1.60 M gets/s | 1.40 M gets/s |
| 2 | 2.58 M | 1.92 M |
| 4 | 4.11 M | 3.06 M |
| 8 | 5.41 M | 3.66 M |
| 16 | 5.12 M | – |

Both scale well below linearly, for the reason 8c measured: taking a read
lock *writes* a shared reader count, so every core fights over one cache
line (`RWMutex.RLock` is an atomic add on `readerCount`). Go is ahead
here, but this isn't a language verdict: the Go benchmark formats keys
into a reused buffer (`fmt.Appendf`), while the Rust one allocates a
`String` per key with `format!` and clones an `Arc` per get. The
point is the **shape**: the same lock gives the same ceiling in both
languages.

### Go and Rust read each other's files

`testdata/rust-kvs/` was written by the Rust binary (set, overwrite,
remove, `compact`, more sets).
`TestReadsAStoreWrittenByRust` opens it, finds the 4 keys, gets the same
stats the Rust CLI printed (`keys 4, log bytes 134, stale 0, segments
2`), then writes, compacts and reopens it as a Go store. The other
direction, by hand:

```text
$ kv -dir /tmp/x set written-by go; kv -dir /tmp/x set lang go; kv -dir /tmp/x set lang "go, then compacted"
$ kvs --dir /tmp/x get lang                      # the Rust binary
go, then compacted
$ kvs --dir /tmp/x stats
keys: 2   log bytes: 76   stale bytes: 18   segments: 1     ← identical to the Go stats
```

A binary format defined by explicit little-endian integers and a
standard CRC is language-neutral. A C++ program that `fwrite`s a struct
wouldn't be: padding and endianness would leak into the file.

### Go concepts in this step

- **`sync.RWMutex`**: `RLock`/`RUnlock` for readers, `Lock` for
  writers. A pending `Lock` blocks *new* readers, so writers can't starve.
- **`errors.Join`** (Go 1.20) in `closeAll`: several errors in one, still
  inspectable with `errors.Is`.
- **`maps.Clone`, `slices.Sorted(maps.Keys(m))`**: the compaction snapshot
  and the oldest-first deletion order.
- **`os.O_EXCL`** in `createSegment`: never overwrite an existing
  segment, the same as Rust's `create_new(true)`.

### Exercises (5b)

4. Shard the index into 16 `RWMutex`-protected maps chosen by
   `hash/maphash`, and rerun `-cpu 1,2,4,8,16`. Where is the ceiling now?
5. Replace the `RWMutex` with `atomic.Pointer[index]` (copy-on-write):
   readers take no lock at all. What does a `Set` cost now?
6. Make `Get` release the lock before reading, safely: give each segment
   a reference count (`atomic.Int32`) and close it when it drops to zero.
   That's `Arc<File>`, written by hand.

---

## Step 5c: the HTTP API, and the experiment that motivated this project

### The API

```text
GET    /keys/{key...}   200 + value | 404          PUT  /keys/{key...}  body = value → 204
DELETE /keys/{key...}   204 | 404                  GET  /stats → JSON   POST /compact → 204
```

- **Go 1.22 patterns:** `mux.HandleFunc("GET /keys/{key...}", ...)` and
  `r.PathValue("key")`. `{key...}` matches the rest of the path, so keys
  may contain slashes. A `POST` to a key path gets **405** automatically.
- **Untrusted sizes:** `http.MaxBytesReader(w, r.Body, MaxValueLen)` stops
  reading past the limit whatever `Content-Length` claims (the same rule
  as "check lengths before allocating" on disk). Store errors map to
  status codes in one place (`ErrNotFound` → 404, too large → 413, closed
  → 503).
- **Server timeouts** (`ReadHeaderTimeout`, `ReadTimeout`,
  `IdleTimeout`): without them, a client that sends half a request holds a
  goroutine and a socket forever (slowloris). `http.ListenAndServe` with
  no `Server` struct has **no timeouts at all**.
- **The `Shutdown` gotcha, caught while writing `kvserver`:**
  `srv.Serve` returns `ErrServerClosed` the moment `Shutdown` *starts*,
  while handlers may still be running. My first version closed the store
  right after `Serve` returned, which would have failed every in-flight
  request with 503. `main` now waits for `Shutdown` itself to return
  (`<-shutdownDone`) before closing the store. The `net/http` docs warn
  about exactly this.
- Tests use `httptest.NewServer` (a real server on a random port):
  binary values, keys with slashes and spaces, 404/405/413, compaction,
  stats, 16 concurrent clients.

```text
$ curl -X PUT --data-binary "hello from curl" 127.0.0.1:4555/keys/greeting     → 204
$ curl 127.0.0.1:4555/keys/greeting                                            → hello from curl
$ kill -INT <kvserver>                                                         → "shut down cleanly"
$ kvs --dir <same dir> get greeting          # the Rust binary
hello from curl
```

### No `spawn_blocking`: measured

The handlers call `s.Set` directly, even with `Options{Sync: true}`,
where each `Set` blocks for a ~500 µs `fsync`. In Rust's `kvs` (8d)
that was the classic async bug, and the fix was `spawn_blocking`.
`cmd/kvlatency` repeats that experiment: 4 clients sending fsynced PUTs
as fast as they can, and a 5th timing GETs of a **missing** key, which
touch no disk.

| | GET p50 | GET p99 | OS threads |
|---|---|---|---|
| Rust/tokio, single-threaded runtime, engine called directly | **5.9 ms** | 17.2 ms | |
| Rust/tokio, single-threaded runtime, `spawn_blocking` | 26 µs | 51 µs | |
| **Go, `GOMAXPROCS=1`**, engine called directly | **37 µs** | 255 µs | 4 |
| Go, `GOMAXPROCS=16`, engine called directly | 49 µs | 115 µs | 13 |

Go with **one** P (scheduler slot, the equivalent of tokio's
`current_thread` runtime) and no special code lands next to Rust's
*fixed* version, not its broken one. Here's why:

```text
goroutine A: Set → write → fsync ──── entersyscall ───────────── exitsyscall
                                      │ sysmon notices A's P has been in a
                                      │ syscall > 20 µs and hands the P to
                                      ▼ another OS thread (M)
goroutine B: GET /keys/missing ─────► runs on the P meanwhile → 37 µs
```

A goroutine in a blocking system call keeps its **OS thread** but gives up
its **P**. The runtime's monitor thread (`sysmon`) takes the P back and runs
other goroutines on another thread. That's why the process has 4 OS threads
with `GOMAXPROCS=1`. Network I/O never blocks a thread at all (the netpoller,
project 2). The p99 is higher than Rust's `spawn_blocking` version: a
goroutine waits until sysmon notices (tens of µs) before its P is handed
off, whereas `spawn_blocking` moves the work away up front.

| | Rust (tokio) | Go |
|---|---|---|
| Blocking call in a request handler | stalls every task on that worker thread | stalls only that goroutine |
| What you must remember | `spawn_blocking` (or `tokio::fs`, `block_in_place`) | nothing (for syscalls) |
| What it costs | an explicit thread handoff per call | an OS thread per blocked goroutine; a cgo call or `LockOSThread` behaves like a blocked syscall too |
| Function colouring | `async fn` vs `fn` | none |

This is the trade-off the whole repo has been circling. Go's runtime
makes blocking cheap and invisible. Rust makes it explicit and
zero-overhead, and the compiler won't tell you when you've got it wrong.

The PUT rate also tells a story: ~1,900 fsynced PUTs/s, because the
writer lock serialises them and each `fsync` takes ~500 µs. Group commit
(exercise 2) is the fix every database uses.

### C++ vs Rust vs Go

| | C++ | Rust | Go |
|---|---|---|---|
| HTTP server | a library (Boost.Beast, Drogon) | a crate (axum/hyper) on tokio | `net/http`, in the standard library, production-grade |
| Request concurrency | thread pool or event loop, your choice | async tasks; blocking needs `spawn_blocking` | a goroutine per request; blocking is fine |
| Body size limits | by hand | `DefaultBodyLimit` (axum) | `http.MaxBytesReader` |
| Graceful shutdown | by hand | `with_graceful_shutdown` (axum) | `Server.Shutdown(ctx)`, but wait for it to return |

### Exercises (5c)

7. **Group commit.** Let concurrent `Set`s share one `fsync`: queue them
   on a channel, have one goroutine write the batch and fsync once, then
   answer every caller. Rerun `kvlatency`. How many fsynced PUTs/s now?
8. Add `ETag`s (the value's CRC) and support `If-None-Match` → 304.
9. Put `02-tcpproxy` in front of two `kvserver`s on different
   directories. Why is that *not* a replicated database?
