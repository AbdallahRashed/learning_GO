// Package pool compares three ways to get a 64 KiB scratch buffer:
// allocate each time, a channel-based free list, and sync.Pool.
package pool

import "sync"

const BufSize = 64 << 10

// Alloc makes a new buffer every time: simplest, all cost goes to the GC.
//
// noinline: in the first version of the benchmark the compiler inlined
// Alloc, saw that the buffer never escaped, and put all 64 KiB on the
// stack, so "alloc" measured 0 allocations. A real buffer is handed to
// other code (a socket, a parser) and escapes; noinline models that.
//
//go:noinline
func Alloc() *[]byte {
	b := make([]byte, BufSize)
	return &b
}

// ChanPool is a classic bounded free list. Every Get and Put goes through
// one channel (one lock), so it serialises under contention, and it
// keeps up to cap buffers alive forever, even when idle.
type ChanPool struct{ free chan *[]byte }

func NewChanPool(n int) *ChanPool { return &ChanPool{free: make(chan *[]byte, n)} }

func (p *ChanPool) Get() *[]byte {
	select {
	case b := <-p.free:
		return b
	default: // empty: allocate
		return Alloc()
	}
}

func (p *ChanPool) Put(b *[]byte) {
	select {
	case p.free <- b:
	default: // full: drop it, the GC will free it
	}
}

// SyncPool wraps sync.Pool. It keeps a cache per P (per CPU), so Get and
// Put are usually lock-free, and it is emptied by the GC: idle buffers
// don't stay around forever.
type SyncPool struct{ p sync.Pool }

func NewSyncPool() *SyncPool {
	return &SyncPool{p: sync.Pool{New: func() any { return Alloc() }}}
}

func (p *SyncPool) Get() *[]byte  { return p.p.Get().(*[]byte) }
func (p *SyncPool) Put(b *[]byte) { p.p.Put(b) }
