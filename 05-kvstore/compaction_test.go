package kvstore

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

var manual = Options{CompactionThreshold: -1}

func openWith(t *testing.T, dir string, opts Options) *Store {
	t.Helper()
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func files(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	m := map[string][]byte{}
	for _, e := range entries {
		m[e.Name()], _ = os.ReadFile(filepath.Join(dir, e.Name()))
	}
	return m
}

func restore(t *testing.T, fs map[string][]byte) string {
	dir := t.TempDir()
	for name, b := range fs {
		os.WriteFile(filepath.Join(dir, name), b, 0o644)
	}
	return dir
}

func TestCompactionReclaimsStaleSpace(t *testing.T) {
	dir := t.TempDir()
	s := openWith(t, dir, manual)
	for i := range 1000 {
		set(t, s, "counter", fmt.Sprint(i))
	}
	set(t, s, "gone", "x")
	s.Remove([]byte("gone"))
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	live := int64(12 + len("counter") + len("999"))
	if st := s.Stats(); st.LogBytes != live || st.StaleBytes != 0 || st.Segments != 2 {
		t.Fatalf("stats %+v", st)
	}
	set(t, s, "after", "compaction")
	s.Close()
	s = open(t, dir)
	if got := contents(t, s); !maps.Equal(got, map[string]string{"counter": "999", "after": "compaction"}) {
		t.Fatalf("after reopen: %v", got)
	}
}

func TestAutomaticCompactionBoundsTheLog(t *testing.T) {
	s := openWith(t, t.TempDir(), Options{CompactionThreshold: 4096})
	for i := range 10000 {
		set(t, s, fmt.Sprintf("k%d", i%10), fmt.Sprintf("value-%d", i))
	}
	if st := s.Stats(); st.LogBytes > 4096+1024 || st.Segments != 2 {
		t.Fatalf("stats %+v (without compaction: ~250 KB)", st)
	}
	if v, _ := get(t, s, "k3"); v != "value-9993" {
		t.Fatalf("k3 = %q", v)
	}
}

// twoCompactions builds a store and returns its files before and after a
// second compaction whose old segments contain tombstones.
func twoCompactions(t *testing.T) (before, after map[string][]byte, want map[string]string) {
	dir := t.TempDir()
	s := openWith(t, dir, manual)
	for i := range 20 {
		set(t, s, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}
	s.Compact() // segments 2 (all 20 keys) and 3 (empty, active)
	for i := range 10 {
		s.Remove([]byte(fmt.Sprintf("k%d", i))) // tombstones in 3 for records in 2
	}
	set(t, s, "k15", "updated")
	before, want = files(t, dir), contents(t, s)
	s.Compact() // segments 4 and 5
	after = files(t, dir)
	if b, a := slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)); !slices.Equal(b, []string{"0000000002.log", "0000000003.log"}) ||
		!slices.Equal(a, []string{"0000000004.log", "0000000005.log"}) {
		t.Fatalf("segments before %v, after %v", b, a)
	}
	return before, after, want
}

func TestCrashWhileWritingTheCompactedSegment(t *testing.T) {
	before, after, want := twoCompactions(t)
	compacted := after["0000000004.log"]
	for cut := 0; cut <= len(compacted); cut++ {
		crashed := maps.Clone(before)
		crashed["0000000004.log"] = compacted[:cut]
		s := open(t, restore(t, crashed))
		if got := contents(t, s); !maps.Equal(got, want) {
			t.Fatalf("crash after %d bytes of the compacted segment: %v", cut, got)
		}
		s.Close()
	}
}

func TestCrashWhileDeletingOldSegments(t *testing.T) {
	before, after, want := twoCompactions(t)
	// Oldest first: 2 goes before 3. Every state the disk can be in:
	for _, kept := range [][]string{{"0000000002.log", "0000000003.log"}, {"0000000003.log"}, {}} {
		crashed := maps.Clone(after)
		for _, name := range kept {
			crashed[name] = before[name]
		}
		s := open(t, restore(t, crashed))
		if got := contents(t, s); !maps.Equal(got, want) {
			t.Fatalf("old segments left %v: %v", kept, got)
		}
		s.Close()
	}
}

// Why the order matters: with 3 (the tombstones) deleted first and 2 left,
// removed keys come back from the dead.
func TestDeletingNewestFirstWouldResurrectRemovedKeys(t *testing.T) {
	before, after, want := twoCompactions(t)
	crashed := maps.Clone(after)
	crashed["0000000002.log"] = before["0000000002.log"]
	s := open(t, restore(t, crashed))
	if v, ok := get(t, s, "k0"); !ok || v != "v0" {
		t.Fatalf("k0 = %q, %v: expected it back from the dead", v, ok)
	}
	if maps.Equal(contents(t, s), want) {
		t.Fatal("contents should differ")
	}
}
