package dupfind

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

// file is shorthand for an in-memory file with the given contents.
func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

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
			fsys:    fstest.MapFS{"a": file("one"), "b": file("two!")},
			want:    nil,
			scanned: 2,
		},
		{
			name: "same size, different contents",
			fsys: fstest.MapFS{"a": file("abc"), "b": file("xyz")},
			want: nil, scanned: 2,
		},
		{
			name: "nested duplicates, sorted by wasted space",
			fsys: fstest.MapFS{
				"x/small1": file("hi"), "y/small2": file("hi"),
				"big1": file("hello world"), "z/big2": file("hello world"), "z/q/big3": file("hello world"),
				"unique": file("only me"),
			},
			want:    [][]string{{"big1", "z/big2", "z/q/big3"}, {"x/small1", "y/small2"}},
			scanned: 6,
		},
		{
			name:    "empty files are never duplicates",
			fsys:    fstest.MapFS{"e1": file(""), "e2": file("")},
			want:    nil,
			scanned: 2,
		},
		{
			name:    "MinSize filters small files",
			fsys:    fstest.MapFS{"a": file("hi"), "b": file("hi"), "c": file("long one"), "d": file("long one")},
			opts:    Options{MinSize: 3},
			want:    [][]string{{"c", "d"}},
			scanned: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Find(tt.fsys, tt.opts)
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
	res, err := Find(fstest.MapFS{"a": file("abc"), "b": file("abc")}, Options{})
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
		FS:   fstest.MapFS{"a": file("same"), "b": file("same"), "c": file("same")},
		fail: "b",
	}
	res, err := Find(fsys, Options{})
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

	res, err := Find(os.DirFS(dir), Options{})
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
