// Package tcpproxy is a layer-4 (TCP) load balancer: it accepts
// connections and relays bytes, unmodified, to one of several backends.
//
//	client ──TCP──► tcpproxy ──TCP──► backend 1
//	       ◄────────    │    ◄────────
//	                    ├────TCP────► backend 2   (chosen by a Balancer,
//	                    └────TCP────► backend 3    only healthy ones)
//
// Each accepted connection gets one goroutine to set it up and two to copy
// bytes (one per direction). Blocking code all the way down: the Go
// runtime turns it into epoll underneath.
package tcpproxy

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Proxy relays every accepted connection to one of Backends.
//
// Backends is required; every other field has a sensible default. A
// Proxy must not be copied after first use (it contains atomics).
type Proxy struct {
	Backends    []*Backend
	Balancer    Balancer      // default &RoundRobin{}
	DialTimeout time.Duration // default 5s
	Logger      *slog.Logger  // default slog.Default()

	// MaxConns caps concurrent connections; 0 means no limit. At the cap
	// the proxy stops calling Accept, so new clients wait in the kernel's
	// listen backlog (backpressure) rather than being refused.
	MaxConns int
	// IdleTimeout closes a connection after this long with no data in
	// either direction; 0 means never. It costs zero-copy relaying, see
	// idle.go.
	IdleTimeout time.Duration
	// DrainTimeout is how long Serve waits for open connections to finish
	// after ctx is cancelled, before closing them; 0 closes them at once.
	DrainTimeout time.Duration

	accepted atomic.Uint64
	active   atomic.Int64
	initOnce sync.Once // sets the default Balancer exactly once, race-free
}

// Serve accepts connections on ln until ctx is cancelled, relaying each
// to a backend.
//
// When ctx is cancelled, Serve closes ln at once (new clients are
// refused), lets open connections finish for up to DrainTimeout, then
// closes whatever is left. It returns nil after every connection
// goroutine has finished. Any other Accept failure is returned.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	if len(p.Backends) == 0 {
		return errors.New("tcpproxy: no backends")
	}
	p.initOnce.Do(func() {
		if p.Balancer == nil {
			p.Balancer = &RoundRobin{}
		}
	})
	// context.AfterFunc (Go 1.21) runs the function in its own goroutine
	// once ctx is done. Closing the listener is the only way to unblock
	// Accept.
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()

	// Connections don't use ctx directly: cancelling ctx must not cut them
	// off while draining. They get connCtx, which keeps ctx's values but
	// not its cancellation (WithoutCancel, Go 1.21) and is cancelled only
	// by forceClose.
	connCtx, forceClose := context.WithCancel(context.WithoutCancel(ctx))
	defer forceClose()
	var conns sync.WaitGroup

	// A buffered channel as a counting semaphore: sending takes a slot,
	// receiving gives it back. nil when unlimited: a nil channel is never
	// ready, so it must not be used in the select below.
	var slots chan struct{}
	if p.MaxConns > 0 {
		slots = make(chan struct{}, p.MaxConns)
	}

	var backoff time.Duration
	for {
		if slots != nil {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				p.drain(&conns, forceClose)
				return nil
			}
		}
		client, err := ln.Accept()
		if err != nil {
			if slots != nil {
				<-slots
			}
			if ctx.Err() != nil {
				p.drain(&conns, forceClose) // we closed the listener: normal shutdown
				return nil
			}
			// Typically EMFILE (out of file descriptors): retrying at once
			// would spin at 100% CPU. Back off, as net/http does.
			if isTemporary(err) {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				p.logger().Warn("accept failed, retrying", "err", err, "in", backoff)
				time.Sleep(backoff)
				continue
			}
			forceClose()
			conns.Wait()
			return err
		}
		backoff = 0
		p.accepted.Add(1)
		conns.Go(func() {
			if slots != nil {
				defer func() { <-slots }()
			}
			p.handle(connCtx, client)
		})
	}
}

// drain waits for every connection to finish, or until DrainTimeout,
// after which it closes the remaining ones and waits for those too.
func (p *Proxy) drain(conns *sync.WaitGroup, forceClose context.CancelFunc) {
	done := make(chan struct{})
	go func() { conns.Wait(); close(done) }()

	if n := p.active.Load(); n > 0 {
		p.logger().Info("draining", "connections", n, "timeout", p.DrainTimeout)
	}
	timer := time.NewTimer(p.DrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		p.logger().Warn("drain timeout: closing connections", "connections", p.active.Load())
		forceClose()
		<-done
	}
}

// Stats is a point-in-time snapshot, for the admin endpoint.
type Stats struct {
	Accepted uint64         `json:"accepted"`
	Active   int64          `json:"active"`
	Backends []BackendStats `json:"backends"`
}

type BackendStats struct {
	Addr    string `json:"addr"`
	Healthy bool   `json:"healthy"`
	Active  int64  `json:"active"`
	Total   uint64 `json:"total"`
}

// Stats reads every counter. Each value is read atomically, but the
// snapshot as a whole is not: a connection may finish between two reads.
// For monitoring that's fine.
func (p *Proxy) Stats() Stats {
	s := Stats{Accepted: p.accepted.Load(), Active: p.active.Load()}
	for _, b := range p.Backends {
		s.Backends = append(s.Backends, BackendStats{b.Addr, b.Healthy(), b.Active(), b.Total()})
	}
	return s
}

// handle owns client: it always closes it.
func (p *Proxy) handle(ctx context.Context, client net.Conn) {
	defer client.Close()
	p.active.Add(1)
	defer p.active.Add(-1)
	log := p.logger().With("client", client.RemoteAddr().String())
	start := time.Now()

	b, backend := p.connect(ctx, log)
	if backend == nil {
		log.Warn("no backend available")
		return
	}
	defer backend.Close()
	b.total.Add(1)
	b.active.Add(1)
	defer b.active.Add(-1)

	// On shutdown, closing both sockets makes the blocked io.Copy calls
	// return. That is how you "cancel" blocking I/O in Go.
	stop := context.AfterFunc(ctx, func() {
		client.Close()
		backend.Close()
	})
	defer stop()

	var up, down int64
	if p.IdleTimeout > 0 {
		c, b := newIdlePair(client, backend, p.IdleTimeout)
		up, down = relay(c, b)
	} else {
		up, down = relay(client, backend) // both *net.TCPConn: splice
	}
	log.Info("connection closed", "backend", b.Addr,
		"up", up, "down", down, "duration", time.Since(start).Round(time.Millisecond))
}

// connect picks a healthy backend and dials it. If the dial fails, the
// backend is marked down (a *passive* health check: real traffic is the
// probe) and the next one is tried, so a client only fails when every
// backend does.
//
// If no backend is healthy, it tries the unhealthy ones anyway ("panic
// mode", as Envoy calls it): health information may be stale, and
// refusing every client is the worst outcome. A successful dial then
// marks the backend healthy again.
func (p *Proxy) connect(ctx context.Context, log *slog.Logger) (*Backend, net.Conn) {
	// cmp.Or returns its first non-zero argument: a default value.
	dialer := net.Dialer{Timeout: cmp.Or(p.DialTimeout, 5*time.Second)}
	tried := make([]*Backend, 0, len(p.Backends))
	for range p.Backends {
		candidates := p.candidates(tried)
		if len(candidates) == 0 {
			return nil, nil
		}
		b := p.Balancer.Pick(candidates)
		tried = append(tried, b)
		conn, err := dialer.DialContext(ctx, "tcp", b.Addr)
		if err == nil {
			if b.healthy.CompareAndSwap(false, true) {
				log.Info("backend up: dial succeeded", "backend", b.Addr)
			}
			return b, conn
		}
		if ctx.Err() != nil {
			return nil, nil // shutting down, not the backend's fault
		}
		if b.healthy.CompareAndSwap(true, false) { // log once, not per client
			log.Warn("backend down: dial failed", "backend", b.Addr, "err", err)
		}
	}
	return nil, nil
}

// candidates returns the healthy backends not in tried, or, if no backend
// at all is healthy, every backend not in tried.
func (p *Proxy) candidates(tried []*Backend) []*Backend {
	var healthy, rest []*Backend
	anyHealthy := false
	for _, b := range p.Backends {
		h := b.Healthy()
		anyHealthy = anyHealthy || h
		if slices.Contains(tried, b) {
			continue
		}
		if h {
			healthy = append(healthy, b)
		} else {
			rest = append(rest, b)
		}
	}
	if anyHealthy {
		return healthy
	}
	return rest // panic mode
}

// relay copies a→b and b→a at the same time until both directions are
// finished, and returns the byte counts.
//
// Each direction ends when its source reports EOF (the peer finished
// sending). It then half-closes its destination (CloseWrite, a TCP FIN)
// so the other side sees EOF too, while the opposite direction keeps
// flowing. Many protocols depend on this: "send the request, shutdown
// the write side, read the full response".
func relay(a, b net.Conn) (aToB, bToA int64) {
	var wg sync.WaitGroup
	wg.Go(func() { aToB = copyAndCloseWrite(b, a) })
	wg.Go(func() { bToA = copyAndCloseWrite(a, b) })
	wg.Wait()
	return aToB, bToA
}

func copyAndCloseWrite(dst, src net.Conn) int64 {
	// When dst and src are both *net.TCPConn, io.Copy calls
	// dst.ReadFrom(src), which on Linux uses splice(2): the bytes move
	// from one socket to the other inside the kernel, never copied into
	// this process.
	n, err := io.Copy(dst, src)
	if err != nil {
		// A reset or a closed socket: the connection is broken. Close
		// dst entirely so the other direction ends too.
		dst.Close()
		return n
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite() // half-close: "no more data from us"
	} else {
		dst.Close()
	}
	return n
}

func isTemporary(err error) bool {
	// net.Error.Temporary is deprecated, but for Accept it is still how
	// the standard library (net/http) recognises EMFILE/ENFILE/ECONNABORTED.
	var ne interface{ Temporary() bool }
	return errors.As(err, &ne) && ne.Temporary()
}

func (p *Proxy) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}
