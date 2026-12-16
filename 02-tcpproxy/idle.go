package tcpproxy

import (
	"errors"
	"net"
	"os"
	"sync/atomic"
	"time"
)

// idleConn closes a connection pair that has been silent, in both
// directions, for longer than timeout.
//
// Each Read and Write arms a deadline. When a Read times out, it only
// gives up if the *other* direction has been quiet too: a client that
// only downloads (sending nothing for minutes) is not idle.
//
// The price: idleConn is not a *net.TCPConn, so io.Copy can't use
// splice(2) any more and copies through a userspace buffer (see the
// README for the measured cost).
type idleConn struct {
	net.Conn // embedded interface: Read, Write, Close, ... are promoted
	timeout  time.Duration
	last     *atomic.Int64 // UnixNano of the last byte moved; shared by the pair
}

func newIdlePair(a, b net.Conn, timeout time.Duration) (*idleConn, *idleConn) {
	last := new(atomic.Int64)
	last.Store(time.Now().UnixNano())
	return &idleConn{a, timeout, last}, &idleConn{b, timeout, last}
}

func (c *idleConn) Read(p []byte) (int, error) {
	for {
		c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
		n, err := c.Conn.Read(p)
		if n > 0 {
			c.last.Store(time.Now().UnixNano())
		}
		if err != nil && errors.Is(err, os.ErrDeadlineExceeded) && n == 0 &&
			time.Since(time.Unix(0, c.last.Load())) < c.timeout {
			continue // quiet here, but the other direction is busy
		}
		return n, err
	}
}

func (c *idleConn) Write(p []byte) (int, error) {
	// A peer that stops reading (zero TCP window) would block Write
	// forever without a deadline.
	c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// CloseWrite must be forwarded by hand: embedding the net.Conn interface
// only promotes net.Conn's methods, and CloseWrite isn't one of them.
// Without this, copyAndCloseWrite's type assertion fails, it falls back
// to Close, and half-closed protocols lose their response
// (TestHalfCloseWithIdleTimeout).
func (c *idleConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}
