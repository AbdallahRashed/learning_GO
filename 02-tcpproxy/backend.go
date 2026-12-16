package tcpproxy

import (
	"math/rand/v2"
	"sync/atomic"
)

// Backend is one upstream server and its live statistics. It is shared
// by every connection goroutine and the health checker, so all mutable
// state is atomic.
//
// A Backend must not be copied after first use (go vet's copylocks
// check enforces this: atomic types contain a noCopy marker). Always
// pass *Backend.
type Backend struct {
	Addr string

	healthy atomic.Bool
	active  atomic.Int64  // connections open right now
	total   atomic.Uint64 // connections ever relayed
}

// NewBackend returns a backend that starts out healthy: traffic flows
// immediately, and the first failures take it out of rotation.
func NewBackend(addr string) *Backend {
	b := &Backend{Addr: addr}
	b.healthy.Store(true)
	return b
}

func (b *Backend) Healthy() bool { return b.healthy.Load() }
func (b *Backend) Active() int64 { return b.active.Load() }
func (b *Backend) Total() uint64 { return b.total.Load() }

// Balancer chooses a backend for a new connection.
//
// candidates is never empty and contains only healthy backends not yet
// tried for this connection. Implementations are called from many
// goroutines at once.
type Balancer interface {
	Pick(candidates []*Backend) *Backend
}

// RoundRobin hands out backends in turn. The zero value is ready to use.
type RoundRobin struct {
	next atomic.Uint64
}

func (r *RoundRobin) Pick(candidates []*Backend) *Backend {
	n := r.next.Add(1) - 1
	return candidates[n%uint64(len(candidates))]
}

// LeastConn picks the backend with the fewest active connections,
// breaking ties randomly so equal backends share the load. Good when
// connections have very different lifetimes (some last hours).
type LeastConn struct{}

func (LeastConn) Pick(candidates []*Backend) *Backend {
	var best *Backend
	ties := 0
	for _, b := range candidates {
		switch a := b.Active(); {
		case best == nil || a < best.Active():
			best, ties = b, 1
		case a == best.Active():
			// Reservoir sampling: each of k tied backends wins with
			// probability 1/k, in a single pass.
			ties++
			if rand.IntN(ties) == 0 { // math/rand/v2 top-level functions are goroutine-safe
				best = b
			}
		}
	}
	return best
}
