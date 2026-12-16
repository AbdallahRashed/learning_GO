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

## Architecture

```text
 cmd/dupfind/main.go        flags, output, exit codes (thin; run() is testable)
        │
        ▼
 dupfind.Find(fsys fs.FS, Options) (*Result, error)
        │
        ├─ stage 1: fs.WalkDir ──► map[size][]path          (no file is opened)
        ├─ stage 2: for sizes with ≥ 2 files: SHA-256 each file ──► map[hash][]path
        └─ groups with ≥ 2 paths, sorted by wasted bytes
```

Grouping by size first is the main optimisation. A file whose size is
unique can't have a duplicate, so it's never read. In the run above, 1.4
GiB of 3.6 GiB was hashed.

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
