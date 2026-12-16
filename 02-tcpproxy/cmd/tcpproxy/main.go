// Command tcpproxy load-balances TCP connections across backends.
//
//	tcpproxy -listen 127.0.0.1:8080 -backend 127.0.0.1:9001 -backend 127.0.0.1:9002 [-balance leastconn]
//
// Stops on Ctrl-C or SIGTERM.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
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

	var wg sync.WaitGroup
	hc := &tcpproxy.HealthCheck{Interval: *interval, Logger: logger}
	wg.Go(func() { hc.Run(ctx, backends) })

	p := &tcpproxy.Proxy{Backends: backends, Balancer: balancer, Logger: logger}
	err = p.Serve(ctx, ln)
	stop() // if Serve failed on its own, stop the health checker too
	wg.Wait()
	if err != nil {
		logger.Error("serve failed", "err", err)
		os.Exit(1)
	}
	logger.Info("shut down")
}
