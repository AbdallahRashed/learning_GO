// Under the race detector, sync.Pool deliberately drops a random quarter
// of Puts (to flush out code that relies on getting its own object back),
// so this test only runs without -race.
//go:build !race

package pool

import (
	"runtime"
	"sync"
	"testing"
)

// sync.Pool is a cache, not an allocator: the GC empties it. Since Go 1.13
// a pooled object survives exactly one GC (in the "victim" cache), so a
// GC in the middle of steady traffic doesn't cause an allocation storm.
//
// The pool keeps a private slot per P (logical CPU). runtime.GC() may
// resume this goroutine on a different P, whose Get can't see the first
// P's private slot, and the first version of this test failed with
// "object lost after one GC". With a single P the test is deterministic.
func TestPoolIsClearedByTheGC(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1)) // set to 1, restore at the end
	created := 0
	p := sync.Pool{New: func() any { created++; return new(int) }}

	x := p.Get().(*int) // created = 1
	p.Put(x)
	runtime.GC() // x moves to the victim cache
	if p.Get().(*int) != x {
		t.Fatal("object lost after one GC")
	}
	p.Put(x)
	runtime.GC()
	runtime.GC() // victim cache dropped
	if p.Get().(*int) == x || created != 2 {
		t.Fatalf("object survived two GCs (created %d)", created)
	}
}
