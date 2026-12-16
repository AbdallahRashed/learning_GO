package escape

import (
	"strings"
	"testing"
)

// Results go to package-level variables so the calls can't be optimised
// away as unused (staticcheck SA4017 flags the bare calls).
var (
	sinkPoint Point
	sinkInt   int
)

// testing.AllocsPerRun turns "this is allocation-free" into a test that
// fails if a future change adds an allocation. It's the cheapest kind of
// performance regression test.
func TestAllocations(t *testing.T) {
	parts := strings.Split("the quick brown fox jumps over the lazy dog", " ")
	m := map[string]int{"fox": 1}
	key := []byte("fox")
	for _, tc := range []struct {
		name string
		fn   func()
		want float64
	}{
		{"ByValue", func() { sinkPoint = ByValue(1, 2) }, 0},
		{"ByPointer", func() { ByPointer(1, 2) }, 1},
		{"SumLocal", func() { SumLocal(1, 2) }, 0},
		{"ToInterface(1000)", func() { ToInterface(1000) }, 1},
		{"ToInterface(7): static table", func() { ToInterface(7) }, 0},
		{"FixedBuffer", func() { FixedBuffer() }, 0},
		{"DynamicBuffer(32): fits the stack buffer", func() { sinkInt = DynamicBuffer(32) }, 0},
		{"DynamicBuffer(1024)", func() { sinkInt = DynamicBuffer(1024) }, 1},
		{"Concat (9 parts)", func() { Concat(parts) }, 8},
		{"Builder (9 parts)", func() { Builder(parts) }, 1},
		{"m[string(b)]", func() { Lookup(m, key) }, 0},
	} {
		if got := testing.AllocsPerRun(100, tc.fn); got != tc.want {
			t.Errorf("%s: %v allocations, want %v", tc.name, got, tc.want)
		}
	}
}

func BenchmarkReturn(b *testing.B) {
	b.Run("by-value", func(b *testing.B) {
		for b.Loop() {
			sinkPoint = ByValue(1, 2)
		}
	})
	b.Run("by-pointer", func(b *testing.B) {
		for b.Loop() {
			ByPointer(1, 2)
		}
	})
}

func BenchmarkStrings(b *testing.B) {
	parts := strings.Split(strings.Repeat("word ", 200), " ")
	b.Run("concat", func(b *testing.B) {
		for b.Loop() {
			Concat(parts)
		}
	})
	b.Run("builder", func(b *testing.B) {
		for b.Loop() {
			Builder(parts)
		}
	})
	b.Run("sprintf", func(b *testing.B) {
		for b.Loop() {
			Sprintf(1, 2)
		}
	})
}
