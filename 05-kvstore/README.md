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
go run ./05-kvstore/cmd/kv stats                  # {"keys": 1, "log_bytes": 50, "stale_bytes": 25}
```

Those numbers (50 and 25) are identical to the Rust `kvs` demo for the
same commands: same format, same bytes.

| Step | Commit | What it adds | Rust counterpart |
|------|--------|--------------|------------------|
| 5a | format, engine, recovery | `encoding/binary`, `hash/crc32`, `io.ReadFull`, `ReadAt`, sentinel and wrapped errors, torn-tail repair, crash at every byte, **native fuzzing** | 8a + 8b |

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
