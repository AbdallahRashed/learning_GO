// Command supervisor runs the programs in a JSON config file, restarting
// them according to their policy.
//
//	supervisor -config 04-supervisor/examples/demo.json
//
// Signals: SIGINT/SIGTERM stop everything gracefully (SIGTERM to each
// program's process group, SIGKILL after its stop_timeout).
// SIGHUP, SIGUSR1 and SIGUSR2 are forwarded to every program.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/AbdallahRashed/learning_GO/04-supervisor"
)

type config struct {
	Programs []supervisor.Program `json:"programs"`
}

func main() {
	// First thing: if we were re-executed as an isolated program's init
	// (PID 1 inside its namespaces), become that and never return.
	supervisor.MaybeRunInit()

	path := flag.String("config", "", "JSON config `file` (required)")
	flag.Parse()
	if *path == "" {
		flag.Usage()
		os.Exit(2)
	}
	cfg, err := load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "supervisor:", err)
		os.Exit(2)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := &supervisor.Supervisor{Programs: cfg.Programs, Output: os.Stdout, Logger: logger}

	// signal.Notify delivers signals on a channel: a normal Go value, read
	// in a normal goroutine. No async-signal-safety rules as in C.
	forward := make(chan os.Signal, 1)
	signal.Notify(forward, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2)
	go func() {
		for sig := range forward {
			logger.Info("forwarding signal", "signal", sig)
			s.Signal(sig.(syscall.Signal))
		}
	}()

	if err := s.Run(ctx); err != nil {
		logger.Error("supervisor failed", "err", err)
		os.Exit(1)
	}
	logger.Info("all programs stopped")
}

func load(path string) (*config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields() // a typo like "restat" is an error, not silently ignored
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}
