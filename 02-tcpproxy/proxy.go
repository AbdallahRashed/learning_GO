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
	"time"
)

// Proxy relays every accepted connection to one of Backends.
//
// Backends is required; every other field has a sensible default.
type Proxy struct {
	Backends    []*Backend
	Balancer    Balancer      // default &RoundRobin{}
	DialTimeout time.Duration // default 5s
	Logger      *slog.Logger  // default slog.Default()

	initOnce sync.Once // sets the default Balancer exactly once, race-free
}

// Serve accepts connections on ln until ctx is cancelled, relaying each
// to the backend. When ctx is cancelled it closes ln and every open
// connection, waits for all connection goroutines to finish, and returns
// nil. Any other Accept failure is returned.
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

	var conns sync.WaitGroup
	defer conns.Wait()

	var backoff time.Duration
	for {
		client, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil // we closed the listener: normal shutdown
			}
			// Typically EMFILE (out of file descriptors): retrying at once
			// would spin at 100% CPU. Back off, as net/http does.
			if isTemporary(err) {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				p.logger().Warn("accept failed, retrying", "err", err, "in", backoff)
				time.Sleep(backoff)
				continue
			}
			return err
		}
		backoff = 0
		conns.Go(func() { p.handle(ctx, client) })
	}
}

// handle owns client: it always closes it.
func (p *Proxy) handle(ctx context.Context, client net.Conn) {
	defer client.Close()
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

	up, down := relay(client, backend)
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
