package tcpproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// quiet is a logger that discards everything (slog.DiscardHandler: Go 1.24).
var quiet = slog.New(slog.DiscardHandler)

// testing.TB is the interface shared by *testing.T and *testing.B, so
// tests and benchmarks use the same helpers.
//
// startBackend runs handler for every connection on a fresh 127.0.0.1
// port and returns the address. Everything stops when the test ends.
func startBackend(t testing.TB, handler func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") // port 0: the kernel picks a free one
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { defer c.Close(); handler(c) })
		}
	})
	return ln.Addr().String()
}

// echo writes back everything it reads, then half-closes.
func echo(c net.Conn) {
	io.Copy(c, c)
	c.(*net.TCPConn).CloseWrite()
}

// startProxy serves p on a fresh port; the returned cancel stops it and
// waits for Serve to return.
func startProxy(t testing.TB, p *Proxy) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, ln) }()
	// sync.OnceFunc (Go 1.21): safe to call twice, explicitly and from
	// t.Cleanup. The second call must not wait for a second result.
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after cancel")
		}
	})
	t.Cleanup(stop)
	return ln.Addr().String(), stop
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second)) // a hung test fails instead of hanging
	return c.(*net.TCPConn)
}

func TestRelaysBothDirections(t *testing.T) {
	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, Logger: quiet})
	c := dial(t, addr)

	// 8 MiB of random bytes: bigger than any socket buffer, so both copy
	// directions must run at the same time or this deadlocks.
	payload := make([]byte, 8<<20)
	rand.Read(payload)
	go func() {
		c.Write(payload)
		c.CloseWrite() // we're done sending: the echo server sees EOF
	}()
	got, err := io.ReadAll(c) // until the echo's FIN comes back through the proxy
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		t.Fatalf("got %d bytes, corrupted or truncated (want %d)", len(got), len(payload))
	}
}

// A backend that only answers after the client has finished sending,
// like `wc` or an HTTP/1.0 server reading a body without Content-Length.
// It only works if the proxy forwards the client's half-close.
func TestHalfCloseIsForwarded(t *testing.T) {
	counter := func(c net.Conn) {
		n, _ := io.Copy(io.Discard, c) // until EOF
		fmt.Fprintf(c, "received %d bytes\n", n)
	}
	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{NewBackend(startBackend(t, counter))}, Logger: quiet})
	c := dial(t, addr)
	c.Write(bytes.Repeat([]byte("x"), 12345))
	c.CloseWrite()
	reply, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v (did the backend ever see EOF?)", err)
	}
	if string(reply) != "received 12345 bytes\n" {
		t.Errorf("reply %q", reply)
	}
}

func TestBackendDownClosesClient(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := ln.Addr().String()
	ln.Close() // nothing listens there now: connections are refused

	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{NewBackend(deadAddr)}, Logger: quiet})
	c := dial(t, addr)
	start := time.Now()
	if n, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read = %d, %v; want EOF", n, err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("took %v to give up on a refused connection", time.Since(start))
	}
}

func TestManyConcurrentClients(t *testing.T) {
	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, Logger: quiet})
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := range 100 {
		wg.Go(func() {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			msg := fmt.Sprintf("hello from client %d", i)
			c.Write([]byte(msg))
			c.(*net.TCPConn).CloseWrite()
			got, err := io.ReadAll(c)
			if err != nil || string(got) != msg {
				errs <- fmt.Errorf("client %d got %q, %v", i, got, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Cancelling Serve's context closes open connections too, and Serve
// waits for every connection goroutine before returning.
func TestShutdownClosesActiveConnections(t *testing.T) {
	before := runtime.NumGoroutine()
	addr, stop := startProxy(t, &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, Logger: quiet})
	c := dial(t, addr)
	c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}

	stop() // returns only after Serve has returned

	if _, err := c.Read(buf); err == nil {
		t.Error("connection still open after shutdown")
	}
	// The backend's goroutines belong to the test; only check the proxy's.
	if n := runtime.NumGoroutine(); n > before+3 {
		t.Errorf("%d goroutines still running (before: %d)", n, before)
	}
}
