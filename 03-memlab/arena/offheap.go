package arena

import (
	"errors"
	"syscall"
	"unsafe"
)

// OffHeap is an array of uint64 in memory mapped directly from the
// kernel (mmap), outside the Go heap. The GC neither scans nor frees it:
// it costs nothing per GC cycle however big it is, and you must call Free.
//
// Rules (break them and you get memory corruption, Go's safety ends here):
//   - never store Go pointers in it: the GC can't see them and will free
//     what they point to;
//   - never use Words after Free: the pages are gone and the access crashes
//     the whole process (see TestUseAfterFreeCrashes).
type OffHeap struct {
	mem   []byte
	Words []uint64
}

// NewOffHeap maps n zeroed words. Linux hands out the pages lazily: only
// the pages you touch use physical memory.
func NewOffHeap(n int) (*OffHeap, error) {
	if n <= 0 {
		return nil, errors.New("arena: size must be positive")
	}
	mem, err := syscall.Mmap(-1, 0, n*8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, err
	}
	// Reinterpret the bytes as uint64s. Valid because mmap returns
	// page-aligned memory (alignment 8 is satisfied) and the length is
	// exactly n*8. unsafe.Slice builds a slice header from a pointer and
	// a length: the Go equivalent of reinterpret_cast<uint64_t*>(p).
	words := unsafe.Slice((*uint64)(unsafe.Pointer(&mem[0])), n)
	return &OffHeap{mem: mem, Words: words}, nil
}

// Free unmaps the memory. Calling it twice is safe; using Words after it
// is not.
func (o *OffHeap) Free() error {
	if o.mem == nil {
		return nil
	}
	err := syscall.Munmap(o.mem)
	o.mem, o.Words = nil, nil
	return err
}
