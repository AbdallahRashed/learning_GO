package kvstore

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func get(t *testing.T, s *Store, key string) (string, bool) {
	t.Helper()
	v, err := s.Get([]byte(key))
	if errors.Is(err, ErrNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(v), true
}

func set(t *testing.T, s *Store, key, value string) {
	t.Helper()
	if err := s.Set([]byte(key), []byte(value)); err != nil {
		t.Fatal(err)
	}
}

// contents returns everything in the store as a map, for comparisons.
func contents(t *testing.T, s *Store) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, k := range s.Keys() {
		v, _ := get(t, s, string(k))
		m[string(k)] = v
	}
	return m
}

func TestSetGetOverwriteRemove(t *testing.T) {
	s := open(t, t.TempDir())
	if _, ok := get(t, s, "a"); ok {
		t.Fatal("empty store has a")
	}
	set(t, s, "a", "1")
	set(t, s, "b", "2")
	set(t, s, "a", "3")
	if v, _ := get(t, s, "a"); v != "3" {
		t.Fatalf("a = %q", v)
	}
	if err := s.Remove([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove([]byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
	if s.Stats().Keys != 1 {
		t.Fatalf("stats %+v", s.Stats())
	}
}

func TestDataSurvivesReopenIncludingRemovals(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	set(t, s, "keep", "yes")
	set(t, s, "gone", "soon")
	set(t, s, "keep", "updated")
	s.Remove([]byte("gone"))
	s.Close()

	s = open(t, dir)
	if got := contents(t, s); !maps.Equal(got, map[string]string{"keep": "updated"}) {
		t.Fatalf("after reopen: %v", got)
	}
}

func TestBinaryAndEmptyKeys(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	key := []byte{0, 255, '\n', 0}
	value := make([]byte, 256)
	for i := range value {
		value[i] = byte(i)
	}
	s.Set(key, value)
	s.Set(nil, nil) // the empty key with the empty value is fine
	s.Close()
	s = open(t, dir)
	if v, err := s.Get(key); err != nil || string(v) != string(value) {
		t.Fatalf("%v %v", v, err)
	}
	if v, err := s.Get([]byte{}); err != nil || len(v) != 0 {
		t.Fatalf("%v %v", v, err)
	}
}

// The same numbers as learning_rust's kvs test: same format, same bytes.
func TestStaleBytesMatchTheRustImplementation(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	set(t, s, "k", "v1")  // 12 + 1 + 2 = 15 bytes
	set(t, s, "k", "v2")  // the first record is now stale
	s.Remove([]byte("k")) // the second record + the 13-byte tombstone
	if st := s.Stats(); st.StaleBytes != 43 || st.LogBytes != 43 {
		t.Fatalf("stats %+v, want 43/43", st)
	}
	s.Close()
	if st := open(t, dir).Stats(); st.StaleBytes != 43 {
		t.Fatalf("after replay %+v", st)
	}
}

func TestCorruptionInTheMiddleIsReportedWithItsOffset(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	set(t, s, "first", "1") // 12 + 5 + 1 = 18 bytes
	set(t, s, "second", "2")
	set(t, s, "third", "3")
	s.Close()
	path := filepath.Join(dir, logName)
	b, _ := os.ReadFile(path)
	b[18+13] ^= 0xFF // inside the second record's key
	os.WriteFile(path, b, 0o644)

	_, err := Open(dir, Options{})
	var ce *CorruptError
	if !errors.As(err, &ce) || ce.Offset != 18 || !errors.Is(err, ErrBadChecksum) {
		t.Fatalf("err = %v", err)
	}
}

func TestOversizedKeyIsRejectedWithoutWriting(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.Set(make([]byte, MaxKeyLen+1), nil); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if s.Stats().LogBytes != 0 {
		t.Fatal("something was written")
	}
}

func TestUseAfterClose(t *testing.T) {
	s := open(t, t.TempDir())
	s.Close()
	if err := s.Set([]byte("k"), nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Set after Close: %v", err)
	}
	if _, err := s.Get([]byte("k")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get after Close: %v", err)
	}
}
