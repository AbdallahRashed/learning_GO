package escape

import (
	"runtime"
	"slices"
	"testing"
)

// A slice is a 3-word header {ptr, len, cap} pointing into a backing
// array. Slicing copies the header, not the data, so two slices can share
// one array. These tests pin down the consequences.

func TestAppendCanOverwriteTheParent(t *testing.T) {
	a := []int{1, 2, 3, 4}
	b := a[:2]        // len 2, cap 4: shares a's array
	b = append(b, 99) // fits in cap: writes into a[2]!
	if a[2] != 99 || &a[2] != &b[2] {
		t.Fatalf("a = %v, b = %v", a, b)
	}

	a = []int{1, 2, 3, 4}
	c := a[:2:2]      // full slice expression: cap 2
	c = append(c, 99) // doesn't fit: append copies to a new array
	if a[2] != 3 || c[2] != 99 {
		t.Fatalf("a = %v, c = %v", a, c)
	}
	// C++: like holding a std::span into a vector and writing past its
	// end, except here it's well-defined and silent. Rust: impossible,
	// a &mut [T] can't grow, and a Vec can't be aliased while mutated.
}

func TestAppendGrowth(t *testing.T) {
	var s []int
	var caps []int
	for i := range 2000 {
		if len(s) == cap(s) {
			caps = append(caps, cap(s))
		}
		s = append(s, i)
	}
	// Measured with Go 1.27 ([]int):
	//   [0 4 8 16 32 64 128 256 512 848 1280 1792]
	// The first allocation is rounded up to 32 bytes (4 ints, not 1),
	// then it doubles, then the factor shrinks towards 1.25x past 256
	// elements, and every size is rounded up to the allocator's size
	// classes (512 -> 848, not 640). Each growth copies the whole slice:
	// preallocate with make([]T, 0, n) when n is known.
	t.Logf("capacities at each growth: %v", caps)
	for i := 2; i < len(caps); i++ {
		factor := float64(caps[i]) / float64(caps[i-1])
		switch {
		case caps[i-1] < 256 && factor != 2:
			t.Errorf("small slices should double: %v", caps)
		case caps[i-1] >= 256 && (factor < 1.25 || factor > 2):
			t.Errorf("large slices should grow by 1.25x-2x: %v", caps)
		}
	}
}

// heapInUse returns live heap bytes after a full GC. Signed, so that a
// difference of two readings can't wrap around.
func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// Keeping a small sub-slice of a big buffer keeps the whole buffer alive:
// the GC sees one pointer into the array and must keep all of it.
func TestSubsliceRetainsTheWholeArray(t *testing.T) {
	keep := func(clone bool) int64 {
		before := heapInUse()
		var headers [][]byte
		for range 50 {
			buf := make([]byte, 1<<20) // say, a file we read
			if clone {
				headers = append(headers, slices.Clone(buf[:16]))
			} else {
				headers = append(headers, buf[:16]) // "just the first 16 bytes"
			}
		}
		used := heapInUse() - before
		runtime.KeepAlive(headers)
		return used
	}
	shared, cloned := keep(false), keep(true)
	t.Logf("50 x 16-byte headers: %d KiB retained as sub-slices, %d KiB cloned", shared>>10, cloned>>10)
	if shared < 45<<20 || cloned > 1<<20 { // ~50 MiB vs ~13 KiB in practice
		t.Errorf("shared %d, cloned %d", shared, cloned)
	}
}
