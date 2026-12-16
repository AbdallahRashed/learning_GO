package weakcache

import (
	"runtime"
	"testing"
	"time"
)

type blob struct{ _ [1 << 20]byte } // 1 MiB; a blank field: only its size matters

// eventually runs the GC until cond holds. Cleanups and finalizers run
// on a separate goroutine some time after the GC frees the object.
func eventually(t *testing.T, cond func() bool) bool {
	t.Helper()
	for range 100 {
		runtime.GC()
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// heapInUse returns live heap bytes after a GC, as int64: differences
// between two readings can be negative, and uint64 subtraction would
// silently wrap around (the first version printed "heap grew by
// 17592186044415 MiB" when the heap had shrunk). Go never traps on
// integer overflow; Rust panics on it in debug builds.
func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func TestValueLivesWhileSomeoneHoldsIt(t *testing.T) {
	var c Cache[string, blob]
	v := new(blob)
	c.Put("a", v)
	runtime.GC()
	if c.Get("a") != v {
		t.Fatal("value collected although v still references it")
	}
	runtime.KeepAlive(v) // v is "used" until here
}

func TestUnreferencedValuesAreFreedAndForgotten(t *testing.T) {
	var c Cache[int, blob]
	before := heapInUse()
	for i := range 100 {
		c.Put(i, new(blob)) // nobody keeps these
	}
	if !eventually(t, func() bool { return c.Len() == 0 }) {
		t.Fatalf("%d entries left; cleanups did not run", c.Len())
	}
	if grown := heapInUse() - before; grown > 10<<20 {
		t.Errorf("heap grew by %d MiB for 100 MiB of unreferenced values", grown>>20)
	}
	if c.Get(42) != nil {
		t.Error("Get returned a collected value")
	}
}

// The cleanup of an old value must not delete a newer value's entry.
func TestReplacedKeyKeepsTheNewValue(t *testing.T) {
	var c Cache[string, blob]
	c.Put("k", new(blob)) // old: unreferenced
	newer := new(blob)
	c.Put("k", newer)
	eventually(t, func() bool { return false }) // give the old cleanup every chance to run
	if c.Get("k") != newer {
		t.Fatal("the old value's cleanup removed the new entry")
	}
	runtime.KeepAlive(newer)
}

// A strong map is the "leak" this package avoids.
func TestStrongMapKeepsEverything(t *testing.T) {
	before := heapInUse()
	strong := map[int]*blob{}
	for i := range 100 {
		strong[i] = new(blob)
	}
	if grown := heapInUse() - before; grown < 90<<20 {
		t.Errorf("only %d MiB retained", grown>>20)
	}
	runtime.KeepAlive(strong)
}

// Finalizers (runtime.SetFinalizer, the old API) don't run for objects in
// a reference cycle: the runtime can't decide which finalizer to run first,
// so the whole cycle is leaked. Cleanups have no such problem, because a
// cleanup never gets the object itself and so can't "resurrect" it.
func TestFinalizerCycleLeaksButCleanupDoesNot(t *testing.T) {
	type cyc struct {
		other *cyc
		_     [64]byte
	}
	finalized, cleaned := make(chan struct{}, 1), make(chan struct{}, 1)
	func() {
		a, b := new(cyc), new(cyc)
		a.other, b.other = b, a // a <-> b
		runtime.SetFinalizer(a, func(*cyc) { finalized <- struct{}{} })

		c, d := new(cyc), new(cyc)
		c.other, d.other = d, c // c <-> d
		runtime.AddCleanup(c, func(struct{}) { cleaned <- struct{}{} }, struct{}{})
	}()
	if !eventually(t, func() bool { return len(cleaned) == 1 }) {
		t.Fatal("cleanup on a cycle never ran")
	}
	if len(finalized) != 0 {
		t.Fatal("finalizer on a cycle ran (documented not to)")
	}
}
