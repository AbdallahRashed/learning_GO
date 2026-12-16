package kvstore

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// testdata/rust-kvs was written by learning_rust's kvs binary (step 8c):
//
//	kvs set language rust; set greeting hello; set greeting "hello from rust"
//	kvs set temp x; rm temp; compact
//	kvs set after-compaction yes; set "key with spaces" "value with spaces"
//
// Same format, same segment names, same compaction scheme: the Go store
// reads it as its own.
func TestReadsAStoreWrittenByRust(t *testing.T) {
	dir := t.TempDir() // a copy: opening may write (it's a store)
	for _, name := range []string{"0000000002.log", "0000000003.log"} {
		b, err := os.ReadFile(filepath.Join("testdata", "rust-kvs", name))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, name), b, 0o644)
	}
	s := open(t, dir)
	want := map[string]string{
		"language":         "rust",
		"greeting":         "hello from rust",
		"after-compaction": "yes",
		"key with spaces":  "value with spaces",
	}
	if got := contents(t, s); !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	// The Rust CLI's `stats` printed: keys 4, log bytes 134, stale 0, segments 2.
	if st := s.Stats(); st != (Stats{Keys: 4, LogBytes: 134, StaleBytes: 0, Segments: 2}) {
		t.Fatalf("stats %+v", st)
	}
	// And it keeps working as a Go store: write, compact, reopen.
	set(t, s, "language", "go")
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if v, _ := get(t, open(t, dir), "language"); v != "go" {
		t.Fatalf("language = %q", v)
	}
}
