// Command tcpproxy relays TCP connections to a backend.
//
//	tcpproxy -listen 127.0.0.1:8080 -backend 127.0.0.1:9000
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
	"syscall"

	"github.com/AbdallahRashed/learning_GO/02-tcpproxy"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to accept connections on")
	backend := flag.String("backend", "", "backend `host:port` (required)")
	flag.Parse()
	if *backend == "" {
		fmt.Fprintln(os.Stderr, "tcpproxy: -backend is required")
		flag.Usage()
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
	logger.Info("proxying", "listen", ln.Addr().String(), "backend", *backend)

	p := &tcpproxy.Proxy{Backend: *backend, Logger: logger}
	if err := p.Serve(ctx, ln); err != nil {
		logger.Error("serve failed", "err", err)
		os.Exit(1)
	}
	logger.Info("shut down")
}
