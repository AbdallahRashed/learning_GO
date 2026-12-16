package tcpproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// named is a backend that sends its name and then waits for the client
// to hang up, so the connection stays "active" as long as the test wants.
func named(name string) func(net.Conn) {
	return func(c net.Conn) {
		c.Write([]byte(name))
		io.Copy(io.Discard, c)
	}
}

// ask connects through the proxy and returns which backend answered.
func ask(t *testing.T, addr string) (string, net.Conn) {
	t.Helper()
	c := dial(t, addr)
	buf := make([]byte, 1)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return string(buf), c
}

func TestRoundRobinSpreadsEvenly(t *testing.T) {
	backends := []*Backend{
		NewBackend(startBackend(t, named("A"))),
		NewBackend(startBackend(t, named("B"))),
		NewBackend(startBackend(t, named("C"))),
	}
	addr, _ := startProxy(t, &Proxy{Backends: backends, Logger: quiet})
	counts := map[string]int{}
	for range 30 {
		name, c := ask(t, addr)
		counts[name]++
		c.Close()
	}
	if counts["A"] != 10 || counts["B"] != 10 || counts["C"] != 10 {
		t.Errorf("counts = %v, want 10 each", counts)
	}
}

func TestLeastConnPicksTheIdleBackend(t *testing.T) {
	byName := map[string]*Backend{
		"A": NewBackend(startBackend(t, named("A"))),
		"B": NewBackend(startBackend(t, named("B"))),
		"C": NewBackend(startBackend(t, named("C"))),
	}
	addr, _ := startProxy(t, &Proxy{
		Backends: []*Backend{byName["A"], byName["B"], byName["C"]},
		Balancer: LeastConn{}, Logger: quiet,
	})

	// Three long-lived connections land on three different backends.
	open := map[string]net.Conn{}
	for range 3 {
		name, c := ask(t, addr)
		if open[name] != nil {
			t.Fatalf("second connection went to busy backend %s", name)
		}
		open[name] = c
	}
	// Free up B; the next connection must go there.
	open["B"].Close()
	waitFor(t, func() bool { return byName["B"].Active() == 0 })
	if name, _ := ask(t, addr); name != "B" {
		t.Errorf("went to %s, want the idle B", name)
	}
}

func TestDeadBackendIsSkippedAndMarkedDown(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := NewBackend(ln.Addr().String())
	ln.Close()
	live := NewBackend(startBackend(t, named("L")))
	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{dead, live}, Logger: quiet})

	for i := range 10 {
		if name, c := ask(t, addr); name != "L" {
			t.Fatalf("connection %d: %q", i, name)
		} else {
			c.Close()
		}
	}
	if dead.Healthy() {
		t.Error("dead backend still marked healthy")
	}
	if dead.Total() != 0 || live.Total() != 10 {
		t.Errorf("totals: dead %d, live %d", dead.Total(), live.Total())
	}
}

// When every backend is marked down, the proxy still tries them: if one
// has actually recovered, clients get through and it's marked up.
func TestPanicModeRecoversStaleHealth(t *testing.T) {
	b := NewBackend(startBackend(t, named("A")))
	b.healthy.Store(false) // stale: it's actually fine
	addr, _ := startProxy(t, &Proxy{Backends: []*Backend{b}, Logger: quiet})
	if name, _ := ask(t, addr); name != "A" {
		t.Fatalf("got %q", name)
	}
	if !b.Healthy() {
		t.Error("successful dial did not mark the backend healthy")
	}
}

// The health checker, on a fake clock. Inside synctest.Test, time only
// moves when every goroutine in the "bubble" is blocked, and then jumps
// straight to the next timer. 60 virtual seconds take microseconds.
func TestHealthCheckRiseAndFall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var up atomic.Bool
		up.Store(true)
		probes := atomic.Int32{}
		b := NewBackend("10.0.0.1:80") // never dialled: the probe is fake
		hc := &HealthCheck{
			Interval: time.Second, Rise: 2, Fall: 3, Logger: quiet,
			Probe: func(context.Context, string) error {
				probes.Add(1)
				if up.Load() {
					return nil
				}
				return errors.New("connection refused")
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { hc.Run(ctx, []*Backend{b}); close(done) }()

		step := func(want bool, why string) {
			t.Helper()
			time.Sleep(time.Second) // exactly one more probe
			synctest.Wait()         // until the checker has handled it
			if b.Healthy() != want {
				t.Fatalf("after probe %d (%s): healthy = %v", probes.Load(), why, !want)
			}
		}
		start := time.Now()
		step(true, "healthy")
		up.Store(false)
		step(true, "1st failure: not yet")
		step(true, "2nd failure: not yet")
		step(false, "3rd failure: down")
		up.Store(true)
		step(false, "1st success: not yet")
		step(true, "2nd success: up")

		cancel()
		<-done
		if elapsed := time.Since(start); elapsed != 6*time.Second {
			t.Errorf("virtual time %v, want exactly 6s", elapsed)
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatal("condition never became true")
		}
		time.Sleep(time.Millisecond)
	}
}
