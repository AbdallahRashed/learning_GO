// Package escape shows where Go puts values: on the goroutine's stack
// (free: gone when the function returns) or on the heap (an allocation
// the garbage collector must later find and free).
//
// The compiler decides, using escape analysis. There is no `new` vs
// stack-variable choice for the programmer as in C++: `&x` of a local is
// fine, the compiler moves x to the heap if it has to. See what it
// decided with:
//
//	go build -gcflags=-m ./03-memlab/escape
//
// The functions are marked //go:noinline so each one is analysed on its
// own, as it would be if it were bigger. Inlining often removes
// allocations: once the callee's body is pasted into the caller, a
// pointer that "escaped" the callee may not escape the caller.
package escape

import (
	"fmt"
	"strings"
)

type Point struct{ X, Y int }

// ByValue returns a copy: no allocation, the result is in registers.
//
//go:noinline
func ByValue(x, y int) Point {
	return Point{x, y}
}

// ByPointer returns the address of a local: the local must outlive the
// call, so it escapes to the heap. In C++ this would be a dangling
// pointer; in Rust it would not compile; in Go it's correct, and costs
// one allocation.
//
//go:noinline
func ByPointer(x, y int) *Point {
	p := Point{x, y}
	return &p
}

// SumLocal takes a pointer to a local, but the pointer never leaves the
// function: p stays on the stack.
//
//go:noinline
func SumLocal(x, y int) int {
	p := Point{x, y}
	q := &p
	return q.X + q.Y
}

// Sink is a package-level variable: anything stored in it outlives every
// function call, so it must be on the heap.
var Sink any

// ToInterface stores an int in an interface. An interface holds a pointer
// to its data, so a non-constant int is boxed on the heap. (Small values
// 0-255 and constants use a static table and don't allocate.)
//
//go:noinline
func ToInterface(n int) {
	Sink = n
}

// FixedBuffer: a constant-size make stays on the stack.
//
//go:noinline
func FixedBuffer() int {
	buf := make([]byte, 1024)
	return len(buf)
}

// DynamicBuffer: the size is only known at run time. Since Go 1.25 the
// compiler reserves a 32-byte buffer on the stack and uses it when n fits;
// larger sizes go to the heap. (-gcflags=-m says "does not escape" either
// way: escaping and heap allocation are not quite the same question.)
//
//go:noinline
func DynamicBuffer(n int) int {
	buf := make([]byte, n)
	return len(buf)
}

// Counter returns a closure. The captured variable `count` outlives
// Counter, so it moves to the heap (with the closure itself).
func Counter() func() int {
	count := 0
	return func() int {
		count++
		return count
	}
}

// Concat builds a string with +=: each step allocates a new string and
// copies everything so far. O(n²) bytes copied.
func Concat(parts []string) string {
	s := ""
	for _, p := range parts {
		s += p
	}
	return s
}

// Builder appends into one growing buffer, and Grow sizes it up front:
// one allocation.
func Builder(parts []string) string {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	var b strings.Builder
	b.Grow(n)
	for _, p := range parts {
		b.WriteString(p)
	}
	return b.String() // no copy: Builder hands over its buffer
}

// Sprintf is convenient but goes through interfaces and reflection:
// several allocations for a tiny string.
func Sprintf(x, y int) string {
	return fmt.Sprintf("(%d,%d)", x, y)
}

// Lookup converts []byte to string only to index the map. The compiler
// recognises m[string(b)] and skips the conversion's allocation.
func Lookup(m map[string]int, key []byte) int {
	return m[string(key)]
}
