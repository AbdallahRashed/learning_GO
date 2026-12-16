package tcpproxy

import (
	"cmp"
	"context"
	"log/slog"
	"net"
	"sync"
	"time"
)

// HealthCheck probes every backend periodically and takes it out of (or
// back into) rotation. Like HAProxy's rise/fall: one lost probe doesn't
// flap a backend, it takes Fall consecutive failures; coming back takes
// Rise consecutive successes.
type HealthCheck struct {
	Interval time.Duration // between probes; default 2s
	Timeout  time.Duration // per probe; default 1s
	Rise     int           // default 2
	Fall     int           // default 3
	// Probe checks one address. Default: a TCP connect. Tests replace it.
	Probe  func(ctx context.Context, addr string) error
	Logger *slog.Logger
}

// Run probes the backends until ctx is cancelled, one goroutine each,
// and returns once they have all stopped.
func (h *HealthCheck) Run(ctx context.Context, backends []*Backend) {
	var wg sync.WaitGroup
	for _, b := range backends {
		wg.Go(func() { h.watch(ctx, b) })
	}
	wg.Wait()
}

func (h *HealthCheck) watch(ctx context.Context, b *Backend) {
	interval := cmp.Or(h.Interval, 2*time.Second)
	rise, fall := cmp.Or(h.Rise, 2), cmp.Or(h.Fall, 3)
	probe := h.Probe
	if probe == nil {
		probe = tcpProbe
	}
	logger := cmp.Or(h.Logger, slog.Default()).With("backend", b.Addr)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Count consecutive results that point *away* from the current state.
	// The state can also change behind our back (the proxy marks a
	// backend down when a dial fails), so the counters are reset whenever
	// a result agrees with the current state.
	var ups, downs int
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pctx, cancel := context.WithTimeout(ctx, cmp.Or(h.Timeout, time.Second))
		err := probe(pctx, b.Addr)
		cancel()

		switch healthy := b.Healthy(); {
		case err == nil && healthy, err != nil && !healthy:
			ups, downs = 0, 0 // nothing new
		case err == nil:
			if ups++; ups >= rise {
				b.healthy.Store(true)
				ups = 0
				logger.Info("backend up")
			}
		default:
			if downs++; downs >= fall {
				b.healthy.Store(false)
				downs = 0
				logger.Warn("backend down", "err", err)
			}
		}
	}
}

func tcpProbe(ctx context.Context, addr string) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}
