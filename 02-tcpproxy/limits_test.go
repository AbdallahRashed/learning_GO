package tcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// serveCtx is like startProxy but hands the caller the cancel function
// and a channel that is closed when Serve has returned.
//
// Closed, not sent on: a sent value is received exactly once, but a
// closed channel is seen by every receiver, here both the test and the
// cleanup. (Sending Serve's error and receiving it twice hung this test.)
func serveCtx(t *testing.T, p *Proxy) (addr string, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	go func() {
		if err := p.Serve(ctx, ln); err != nil {
			t.Errorf("Serve: %v", err)
		}
		close(ch)
	}()
	t.Cleanup(func() { cancel(); <-ch })
	return ln.Addr().String(), cancel, ch
}

func roundTrip(c net.Conn, msg string) (string, error) {
	if _, err := c.Write([]byte(msg)); err != nil {
		return "", err
	}
	buf := make([]byte, len(msg))
	_, err := io.ReadFull(c, buf)
	return string(buf), err
}

func TestDrainLetsActiveConnectionsFinish(t *testing.T) {
	p := &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, DrainTimeout: 5 * time.Second, Logger: quiet}
	addr, cancel, done := serveCtx(t, p)
	c := dial(t, addr)
	if got, err := roundTrip(c, "before"); err != nil || got != "before" {
		t.Fatalf("%q %v", got, err)
	}

	cancel() // shutdown begins: drain
	waitFor(t, func() bool {
		_, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		return err != nil // listener closed: new clients refused
	})
	if got, err := roundTrip(c, "during drain"); err != nil || got != "during drain" {
		t.Fatalf("open connection broken during drain: %q %v", got, err)
	}
	select {
	case <-done:
		t.Fatal("Serve returned while a connection was still open")
	case <-time.After(100 * time.Millisecond):
	}
	c.Close() // the last client leaves
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after the last connection closed")
	}
}

func TestDrainTimeoutClosesStragglers(t *testing.T) {
	p := &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, DrainTimeout: 200 * time.Millisecond, Logger: quiet}
	addr, cancel, done := serveCtx(t, p)
	c := dial(t, addr)
	roundTrip(c, "x")

	start := time.Now()
	cancel()
	<-done
	if d := time.Since(start); d < 200*time.Millisecond || d > 2*time.Second {
		t.Errorf("Serve returned after %v, want ~200ms", d)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("straggler connection still open")
	}
}

func TestMaxConnsAppliesBackpressure(t *testing.T) {
	p := &Proxy{Backends: []*Backend{NewBackend(startBackend(t, echo))}, MaxConns: 2, Logger: quiet}
	addr, _, _ := serveCtx(t, p)
	c1, c2 := dial(t, addr), dial(t, addr)
	roundTrip(c1, "1")
	roundTrip(c2, "2")

	// The third TCP handshake still succeeds: the kernel completes it and
	// queues the connection in the listen backlog. The proxy just doesn't
	// Accept it yet, so nothing comes back.
	c3 := dial(t, addr)
	c3.Write([]byte("3"))
	c3.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _ := c3.Read(make([]byte, 1)); n != 0 {
		t.Fatal("third connection served while two were open")
	}
	c3.SetReadDeadline(time.Now().Add(5 * time.Second))

	c1.Close() // frees a slot: c3 is accepted, and its queued byte is relayed
	buf := make([]byte, 1)
	if _, err := io.ReadFull(c3, buf); err != nil || buf[0] != '3' {
		t.Fatalf("after a slot freed: %q %v", buf, err)
	}
	if s := p.Stats(); s.Accepted != 3 {
		t.Errorf("accepted = %d", s.Accepted)
	}
}

func TestIdleTimeout(t *testing.T) {
	const idle = 150 * time.Millisecond
	// A backend that streams a byte every 50ms after any input.
	streamer := func(c net.Conn) {
		c.Read(make([]byte, 1))
		for range 10 {
			if _, err := c.Write([]byte("s")); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	p := &Proxy{Backends: []*Backend{NewBackend(startBackend(t, streamer))}, IdleTimeout: idle, Logger: quiet}
	addr, _, _ := serveCtx(t, p)

	t.Run("silent connection is closed", func(t *testing.T) {
		c := dial(t, addr)
		start := time.Now()
		if _, err := c.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("read: %v, want EOF", err)
		}
		if d := time.Since(start); d < idle || d > idle+time.Second {
			t.Errorf("closed after %v, want ~%v", d, idle)
		}
	})
	t.Run("one-way traffic keeps it open", func(t *testing.T) {
		c := dial(t, addr)
		c.Write([]byte("go")) // then the client stays silent for 500ms
		got, err := io.ReadAll(c)
		if len(got) != 10 {
			t.Fatalf("got %d of 10 streamed bytes before %v (the silent direction timed out?)", len(got), err)
		}
	})
}

// Half-close must survive the idle-timeout wrapper too.
func TestHalfCloseWithIdleTimeout(t *testing.T) {
	counter := func(c net.Conn) {
		n, _ := io.Copy(io.Discard, c)
		fmt.Fprintf(c, "received %d bytes\n", n)
	}
	p := &Proxy{Backends: []*Backend{NewBackend(startBackend(t, counter))}, IdleTimeout: time.Minute, Logger: quiet}
	addr, _, _ := serveCtx(t, p)
	c := dial(t, addr)
	c.Write(bytes.Repeat([]byte("x"), 1000))
	c.CloseWrite()
	if reply, _ := io.ReadAll(c); string(reply) != "received 1000 bytes\n" {
		t.Errorf("reply %q", reply)
	}
}

func TestAdminMetrics(t *testing.T) {
	b := NewBackend(startBackend(t, echo))
	p := &Proxy{Backends: []*Backend{b}, Logger: quiet}
	addr, _, _ := serveCtx(t, p)
	c := dial(t, addr)
	roundTrip(c, "hi")

	// httptest.NewRecorder: call the handler directly, no server needed.
	rec := httptest.NewRecorder()
	p.AdminHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var s Stats
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Accepted != 1 || s.Active != 1 || len(s.Backends) != 1 || !s.Backends[0].Healthy || s.Backends[0].Active != 1 {
		t.Errorf("stats = %+v", s)
	}

	rec = httptest.NewRecorder()
	p.AdminHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/debug/pprof/goroutine?debug=1", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("tcpproxy.relay")) {
		t.Errorf("pprof goroutine dump: status %d, no relay goroutine in it", rec.Code)
	}

	rec = httptest.NewRecorder()
	p.AdminHandler().ServeHTTP(rec, httptest.NewRequest("POST", "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics: status %d", rec.Code)
	}
}
