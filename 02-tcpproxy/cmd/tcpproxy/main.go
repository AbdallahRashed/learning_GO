// Command tcpproxy load-balances TCP connections across backends.
//
//	tcpproxy -listen 127.0.0.1:8080 -backend 127.0.0.1:9001 -backend 127.0.0.1:9002 \
//	         [-balance leastconn] [-max-conns N] [-idle-timeout D] [-drain D] [-admin 127.0.0.1:9090]
//
// Ctrl-C or SIGTERM starts a graceful drain; a second one exits at once.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/AbdallahRashed/learning_GO/02-tcpproxy"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to accept connections on")
	var backends []*tcpproxy.Backend
	// flag.Func: a flag that may be repeated; the function runs per use.
	flag.Func("backend", "backend `host:port` (repeat for several)", func(addr string) error {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return err
		}
		backends = append(backends, tcpproxy.NewBackend(addr))
		return nil
	})
	balance := flag.String("balance", "roundrobin", "roundrobin or leastconn")
	interval := flag.Duration("health-interval", 2*time.Second, "time between health probes")
	maxConns := flag.Int("max-conns", 0, "maximum concurrent connections (0 = unlimited)")
	idle := flag.Duration("idle-timeout", 0, "close connections idle this long (0 = never; disables zero-copy)")
	drain := flag.Duration("drain", 10*time.Second, "on shutdown, wait this long for connections to finish")
	admin := flag.String("admin", "", "serve /metrics and /debug/pprof on this `address` (keep it private)")
	flag.Parse()
	if len(backends) == 0 {
		fmt.Fprintln(os.Stderr, "tcpproxy: at least one -backend is required")
		flag.Usage()
		os.Exit(2)
	}
	var balancer tcpproxy.Balancer
	switch *balance {
	case "roundrobin":
		balancer = &tcpproxy.RoundRobin{}
	case "leastconn":
		balancer = tcpproxy.LeastConn{}
	default:
		fmt.Fprintf(os.Stderr, "tcpproxy: unknown -balance %q\n", *balance)
		os.Exit(2)
	}

	// Structured logging: key=value pairs, machine-parsable.
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		logger.Error("listen failed", "err", err)
		os.Exit(1)
	}
	logger.Info("proxying", "listen", ln.Addr().String(), "backends", len(backends), "balance", *balance)

	// The first signal cancels ctx and starts the drain. stop() restores
	// the default signal behaviour, so a second Ctrl-C kills the process.
	context.AfterFunc(ctx, stop)

	var wg sync.WaitGroup
	hc := &tcpproxy.HealthCheck{Interval: *interval, Logger: logger}
	wg.Go(func() { hc.Run(ctx, backends) })

	p := &tcpproxy.Proxy{
		Backends: backends, Balancer: balancer, Logger: logger,
		MaxConns: *maxConns, IdleTimeout: *idle, DrainTimeout: *drain,
	}
	if *admin != "" {
		srv := &http.Server{Addr: *admin, Handler: p.AdminHandler(), ReadHeaderTimeout: 5 * time.Second}
		wg.Go(func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("admin server failed", "err", err)
			}
		})
		// Shutdown: stop accepting, wait for in-flight requests. Same idea
		// as the proxy's drain, built into net/http.
		context.AfterFunc(ctx, func() { srv.Shutdown(context.Background()) })
		logger.Info("admin endpoint", "addr", *admin)
	}

	err = p.Serve(ctx, ln)
	stop() // if Serve failed on its own, stop the health checker too
	wg.Wait()
	if err != nil {
		logger.Error("serve failed", "err", err)
		os.Exit(1)
	}
	logger.Info("shut down")
}
