// Command kvserver serves a store over HTTP until Ctrl-C.
//
//	kvserver -dir kvs-data -addr 127.0.0.1:4000 [-sync]
//	curl -X PUT --data-binary hello 127.0.0.1:4000/keys/greeting
//	curl 127.0.0.1:4000/keys/greeting
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/AbdallahRashed/learning_GO/05-kvstore"
)

func main() {
	dir := flag.String("dir", "kvs-data", "store `directory`")
	addr := flag.String("addr", "127.0.0.1:4000", "listen address (port 0 picks a free one)")
	sync := flag.Bool("sync", false, "fsync every write")
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	store, err := kvstore.Open(*dir, kvstore.Options{Sync: *sync})
	if err != nil {
		logger.Error("open failed", "err", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		logger.Error("listen failed", "err", err)
		os.Exit(1)
	}
	logger.Info("serving", "addr", ln.Addr().String(), "dir", *dir, "sync", *sync)

	srv := &http.Server{
		Handler: kvstore.Handler(store),
		// Timeouts: without them, a client that sends half a request
		// holds a goroutine and a socket forever (slowloris).
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		stop() // a second Ctrl-C kills the process
		// Shutdown: stop accepting, then wait for in-flight requests.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown timed out", "err", err)
		}
	}()

	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("serve failed", "err", err)
		stop() // start the shutdown path so shutdownDone gets closed
	}
	// The net/http gotcha: Serve returns ErrServerClosed as soon as
	// Shutdown *starts*, while handlers may still be running. Closing the
	// store here would fail those requests (503). Wait for Shutdown to
	// return first.
	<-shutdownDone
	if err := store.Close(); err != nil {
		logger.Error("close failed", "err", err)
		os.Exit(1)
	}
	logger.Info("shut down cleanly")
}
