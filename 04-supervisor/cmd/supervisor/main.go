// Command supervisor runs the programs in a JSON config file, restarting
// them according to their policy, until Ctrl-C.
//
//	supervisor -config 04-supervisor/examples/demo.json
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
