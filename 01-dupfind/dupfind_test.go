package dupfind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

// file is shorthand for an in-memory file with the given contents.
func content(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

func TestFind(t *testing.T) {
	// Table-driven tests: Go's standard style. Each case is a row; the
	// loop body is the test. t.Run gives every row its own name.
	tests := []struct {
		name    string
		fsys    fstest.MapFS
		opts    Options
		want    [][]string // expected groups' paths, in result order
		scanned int
	}{
		{
			name:    "no duplicates",
			fsys:    fstest.MapFS{"a": content("one"), "b": content("two!")},
			want:    nil,
			scanned: 2,
		},
		{
			name: "same size, different contents",
			fsys: fstest.MapFS{"a": content("abc"), "b": content("xyz")},
			want: nil, scanned: 2,
		},
		{
			name: "nested duplicates, sorted by wasted space",
			fsys: fstest.MapFS{
				"x/small1": content("hi"), "y/small2": content("hi"),
				"big1": content("hello world"), "z/big2": content("hello world"), "z/q/big3": content("hello world"),
				"unique": content("only me"),
			},
			want:    [][]string{{"big1", "z/big2", "z/q/big3"}, {"x/small1", "y/small2"}},
			scanned: 6,
		},
		{
			name:    "empty files are never duplicates",
			fsys:    fstest.MapFS{"e1": content(""), "e2": content("")},
			want:    nil,
			scanned: 2,
		},
		{
			name:    "MinSize filters small files",
			fsys:    fstest.MapFS{"a": content("hi"), "b": content("hi"), "c": content("long one"), "d": content("long one")},
			opts:    Options{MinSize: 3},
			want:    [][]string{{"c", "d"}},
			scanned: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Find(context.Background(), tt.fsys, tt.opts)
			if err != nil {
				t.Fatalf("Find: %v", err)
			}
			if res.FilesScanned != tt.scanned {
				t.Errorf("FilesScanned = %d, want %d", res.FilesScanned, tt.scanned)
			}
			var got [][]string
			for _, g := range res.Groups {
				got = append(got, g.Paths)
			}
			if !equalGroups(got, tt.want) {
				t.Errorf("groups = %q, want %q", got, tt.want)
			}
		})
	}
}

func equalGroups(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}

func TestGroupFields(t *testing.T) {
	res, err := Find(context.Background(), fstest.MapFS{"a": content("abc"), "b": content("abc")}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	g := res.Groups[0]
	const sha256OfABC = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if g.Size != 3 || g.Hash != sha256OfABC || g.Wasted() != 3 {
		t.Errorf("got %+v (wasted %d)", g, g.Wasted())
	}
	if res.BytesHashed != 6 {
		t.Errorf("BytesHashed = %d, want 6", res.BytesHashed)
	}
}

// failingFS wraps another fs.FS and fails to open one path.
//
// Embedding: the unnamed fs.FS field "promotes" its methods, so
// failingFS gets every method of the wrapped FS for free and overrides
// only Open. This is how Go does what C++ does with inheritance.
type failingFS struct {
	fs.FS
	fail string
}

func (f failingFS) Open(name string) (fs.File, error) {
	if name == f.fail {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return f.FS.Open(name)
}

func TestUnreadableFileIsReportedAndSkipped(t *testing.T) {
	fsys := failingFS{
		FS:   fstest.MapFS{"a": content("same"), "b": content("same"), "c": content("same")},
		fail: "b",
	}
	res, err := Find(context.Background(), fsys, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || len(res.Groups[0].Paths) != 2 {
		t.Fatalf("groups = %+v, want a and c", res.Groups)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("errors = %v, want 1", res.Errors)
	}
	// errors.Is walks the chain of wrapped errors: PathError wraps
	// ErrPermission. In C++ this would be a catch on a base class; in Rust
	// a match on an enum variant.
	if !errors.Is(res.Errors[0], fs.ErrPermission) {
		t.Errorf("error %v is not ErrPermission", res.Errors[0])
	}
	var pe *fs.PathError
	if !errors.As(res.Errors[0], &pe) || pe.Path != "b" {
		t.Errorf("error %v: want a *PathError for b", res.Errors[0])
	}
}

// The same code on a real directory, including things MapFS can't model:
// symlinks and permissions.
func TestRealDirectory(t *testing.T) {
	dir := t.TempDir() // deleted automatically when the test ends
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "payload")
	write("sub/b.txt", "payload")
	write("locked/c.txt", "payload")
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "locked"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "locked"), 0o755) }) // so TempDir can delete it

	res, err := Find(context.Background(), os.DirFS(dir), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || !equalGroups([][]string{res.Groups[0].Paths}, [][]string{{"a.txt", "sub/b.txt"}}) {
		t.Errorf("groups = %+v; the symlink must not count as a copy", res.Groups)
	}
	if os.Geteuid() != 0 { // root ignores permissions
		if len(res.Errors) != 1 || !errors.Is(res.Errors[0], fs.ErrPermission) {
			t.Errorf("errors = %v, want one permission error for locked/", res.Errors)
		}
	}
}

// countingFS records how many bytes are read through it.
type countingFS struct {
	fs.FS
	read *atomic.Int64 // shared by all workers: must be atomic
}

func (c countingFS) Open(name string) (fs.File, error) {
	f, err := c.FS.Open(name)
	if err != nil {
		return nil, err
	}
	// Don't wrap directories: countingFile embeds the fs.File *interface*,
	// which promotes only Read/Stat/Close. A directory's ReadDir method
	// would be hidden, and fs.WalkDir would fail with "readdir .: not
	// implemented" (the "optional interface" trap, see README).
	if info, err := f.Stat(); err == nil && info.IsDir() {
		return f, nil
	}
	return countingFile{f, c.read}, nil
}

type countingFile struct {
	fs.File
	read *atomic.Int64
}

func (c countingFile) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func TestFilesThatDifferEarlyAreNeverReadInFull(t *testing.T) {
	const size = 1 << 20
	a := bytes.Repeat([]byte{'x'}, size)
	b := bytes.Clone(a)
	b[0] = 'y' // differs in the first byte
	c := bytes.Clone(a)
	c[size-1] = 'z' // differs only in the last byte
	read := new(atomic.Int64)
	fsys := countingFS{FS: fstest.MapFS{
		"a": {Data: a}, "b": {Data: b}, "c": {Data: c}, "a-copy": {Data: bytes.Clone(a)},
	}, read: read}

	res, err := Find(context.Background(), fsys, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || !equalGroups([][]string{res.Groups[0].Paths}, [][]string{{"a", "a-copy"}}) {
		t.Fatalf("groups = %+v, errors = %v", res.Groups, res.Errors)
	}
	// 4 prefixes; then a, a-copy and c share a prefix and are read fully.
	// b never is.
	want := int64(4*PrefixSize + 3*size)
	if res.BytesHashed != want || read.Load() != want {
		t.Errorf("BytesHashed = %d, read = %d, want %d", res.BytesHashed, read.Load(), want)
	}
}

// Same input, any number of workers: same output.
func TestResultsDoNotDependOnWorkers(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) // seeded: the same tree every run
	fsys := fstest.MapFS{}
	for i := range 300 {
		size := rng.IntN(3) * 3000 // 0, 3000 or 6000 bytes: lots of size collisions
		data := make([]byte, size)
		for j := range data {
			data[j] = byte(rng.IntN(2)) // tiny alphabet: some real duplicates
		}
		if size > 0 && rng.IntN(4) == 0 {
			data = bytes.Repeat([]byte{'d'}, size) // guaranteed duplicates
		}
		fsys[fmt.Sprintf("dir%d/f%03d", i%7, i)] = &fstest.MapFile{Data: data}
	}

	want, err := Find(context.Background(), fsys, Options{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Groups) == 0 {
		t.Fatal("test tree has no duplicates")
	}
	for _, workers := range []int{2, 7, 64} {
		got, err := Find(context.Background(), fsys, Options{Workers: workers})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("workers=%d: result differs from workers=1", workers)
		}
	}
}

func TestMapParallelKeepsOrder(t *testing.T) {
	in := make([]int, 1000)
	for i := range in {
		in[i] = i
	}
	out, _ := mapParallel(context.Background(), in, 8, func(_ context.Context, x int) int { return x * x })
	for i, v := range out {
		if v != i*i {
			t.Fatalf("out[%d] = %d", i, v)
		}
	}
	if got, _ := mapParallel(context.Background(), []int{}, 8, func(_ context.Context, x int) int { return x }); len(got) != 0 {
		t.Errorf("empty input gave %v", got)
	}
}
