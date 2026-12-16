// Package layout shows how Go lays out values in memory: field padding,
// the size of built-in types, and false sharing between CPU cores.
//
// Go, like C and C++, aligns each field to its natural alignment and never
// reorders fields. Field order is your job (Rust, by contrast, reorders
// fields unless you ask for #[repr(C)]).
package layout

import "sync/atomic"

// Padded wastes space: every small field is followed by padding so the
// next int64/int32 is aligned.
//
//	offset: 0  a  | 1-7 padding | 8-15 b | 16 c | 17-19 pad | 20-23 d | 24 e | 25-31 pad
type Padded struct {
	A bool
	B int64
	C bool
	D int32
	E bool
}

// Packed holds the same fields, largest first: 16 bytes instead of 32.
//
//	offset: 0-7 b | 8-11 d | 12 a | 13 c | 14 e | 15 pad
type Packed struct {
	B int64
	D int32
	A bool
	C bool
	E bool
}

// SumPadded and SumPacked touch every element; the packed slice is half
// the bytes, so half the cache misses on large inputs.
func SumPadded(xs []Padded) (n int64) {
	for i := range xs {
		n += xs[i].B + int64(xs[i].D)
	}
	return n
}

func SumPacked(xs []Packed) (n int64) {
	for i := range xs {
		n += xs[i].B + int64(xs[i].D)
	}
	return n
}

// Counters puts two hot counters next to each other: they share one
// 64-byte cache line, so two cores incrementing *different* counters
// still fight over the same line ("false sharing").
type Counters struct {
	A atomic.Int64
	B atomic.Int64
}

// PaddedCounters gives each counter its own cache line.
// (C++: alignas(std::hardware_destructive_interference_size);
// Rust: crossbeam's CachePadded<T> or #[repr(align(64))].)
type PaddedCounters struct {
	A atomic.Int64
	_ [56]byte // 8 + 56 = 64: B starts on the next cache line
	B atomic.Int64
	_ [56]byte
}
