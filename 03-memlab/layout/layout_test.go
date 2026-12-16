package layout

import (
	"fmt"
	"sync"
	"testing"
	"unsafe"
)

// unsafe.Sizeof/Alignof/Offsetof are evaluated at compile time; they
// don't make the code unsafe, they just live in the unsafe package.
func TestSizes(t *testing.T) {
	var s string
	var sl []int
	var i any
	var m map[int]int
	var ch chan int
	var f func()
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"Padded", unsafe.Sizeof(Padded{}), 32},
		{"Packed", unsafe.Sizeof(Packed{}), 16},
		{"Padded.B offset", unsafe.Offsetof(Padded{}.B), 8},
		{"Padded.D offset", unsafe.Offsetof(Padded{}.D), 20},
		{"Packed.A offset", unsafe.Offsetof(Packed{}.A), 12},
		{"string: pointer + len", unsafe.Sizeof(s), 16},
		{"slice: pointer + len + cap", unsafe.Sizeof(sl), 24},
		{"interface: type + data pointer", unsafe.Sizeof(i), 16},
		{"map: one pointer", unsafe.Sizeof(m), 8},
		{"chan: one pointer", unsafe.Sizeof(ch), 8},
		{"func: one pointer", unsafe.Sizeof(f), 8},
		{"struct{}: zero", unsafe.Sizeof(struct{}{}), 0},
		{"PaddedCounters: two cache lines", unsafe.Sizeof(PaddedCounters{}), 128},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %d bytes, want %d", tc.name, tc.got, tc.want)
		}
	}
}

// go test -run '^$' -bench Sum ./03-memlab/layout
func BenchmarkSum(b *testing.B) {
	const n = 4 << 20 // 4M elements: 128 MiB padded, 64 MiB packed, far beyond L3
	padded := make([]Padded, n)
	packed := make([]Packed, n)
	for i := range n {
		padded[i] = Padded{B: int64(i), D: 1}
		packed[i] = Packed{B: int64(i), D: 1}
	}
	b.Run("padded-32B", func(b *testing.B) {
		b.SetBytes(n * 32)
		for b.Loop() {
			SumPadded(padded)
		}
	})
	b.Run("packed-16B", func(b *testing.B) {
		b.SetBytes(n * 16)
		for b.Loop() {
			SumPacked(packed)
		}
	})
}

// Two goroutines each hammer their own counter.
func BenchmarkFalseSharing(b *testing.B) {
	run := func(b *testing.B, a, c interface{ Add(int64) int64 }) {
		const perGoroutine = 1 << 20
		for b.Loop() {
			var wg sync.WaitGroup
			wg.Go(func() {
				for range perGoroutine {
					a.Add(1)
				}
			})
			wg.Go(func() {
				for range perGoroutine {
					c.Add(1)
				}
			})
			wg.Wait()
		}
	}
	b.Run("same-cache-line", func(b *testing.B) {
		var c Counters
		run(b, &c.A, &c.B)
	})
	b.Run("padded", func(b *testing.B) {
		var c PaddedCounters
		run(b, &c.A, &c.B)
	})
}

func Example() {
	fmt.Println(unsafe.Sizeof(Padded{}), unsafe.Sizeof(Packed{}))
	// Output: 32 16
}
