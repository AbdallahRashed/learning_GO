package kvstore

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	writers, readers = 4, 4
	writes, keysPer  = 2000, 50
)

// Writers, readers and frequent automatic compaction at the same time.
// Run with -race (make does).
func TestReadersWritersAndCompactionInParallel(t *testing.T) {
	dir := t.TempDir()
	s := openWith(t, dir, Options{CompactionThreshold: 16 << 10})
	set(t, s, "fixed", "always here")
	var done atomic.Bool
	var reads atomic.Int64
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range writes {
				if err := s.Set([]byte(fmt.Sprintf("w%d-k%d", w, i%keysPer)), []byte(fmt.Sprintf("w%d-v%d", w, i))); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	var rg sync.WaitGroup
	for range readers {
		rg.Go(func() {
			for !done.Load() {
				// Never missing, never torn, even mid-compaction.
				if v, err := s.Get([]byte("fixed")); err != nil || string(v) != "always here" {
					t.Errorf("fixed = %q, %v", v, err)
					return
				}
				if v, err := s.Get([]byte("w1-k7")); err == nil && !bytes.HasPrefix(v, []byte("w1-v")) {
					t.Errorf("torn value %q", v)
					return
				}
				reads.Add(2)
			}
		})
	}
	wg.Wait()
	done.Store(true)
	rg.Wait()

	check := func(s *Store) {
		t.Helper()
		if n := s.Stats().Keys; n != writers*keysPer+1 {
			t.Fatalf("%d keys", n)
		}
		for w := range writers {
			for k := range keysPer {
				want := fmt.Sprintf("w%d-v%d", w, writes-keysPer+k)
				if v, _ := get(t, s, fmt.Sprintf("w%d-k%d", w, k)); v != want {
					t.Fatalf("w%d-k%d = %q, want %q", w, k, v, want)
				}
			}
		}
	}
	check(s)
	if st := s.Stats(); st.LogBytes > 64<<10 {
		t.Errorf("compaction didn't run: %+v", st)
	}
	t.Logf("%d reads during the writes", reads.Load())
	s.Close()
	check(open(t, dir))
}

func TestConcurrentRemovesSucceedExactlyOnce(t *testing.T) {
	s := openWith(t, t.TempDir(), manual)
	for round := range 100 {
		set(t, s, "contested", "x")
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := s.Remove([]byte("contested")); err == nil {
					wins.Add(1)
				} else if !errors.Is(err, ErrNotFound) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("round %d: %d removes succeeded", round, wins.Load())
		}
	}
	record := int64(12 + len("contested"))
	if st := s.Stats(); st.LogBytes != 100*(record+1+record) {
		t.Fatalf("log %d bytes: a duplicate tombstone was written", st.LogBytes)
	}
}
