// Command dupfind lists files with identical contents.
//
//	dupfind [-min-size BYTES] [-json] [-workers N] [-timeout D] [-progress] [DIR]
//
// Exit status: 0 on success, 1 if some files couldn't be read (results
// are still printed), 2 on bad usage, 130 when interrupted (Ctrl-C).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/AbdallahRashed/learning_GO/01-dupfind"
)

func main() {
	// All the logic is in run, which takes its inputs and outputs as
	// parameters, so tests can call it directly. main only wires it to the
	// real process.
	//
	// NotifyContext returns a context that is cancelled on the first
	// SIGINT (Ctrl-C) or SIGTERM. stop() restores the default behaviour,
	// so a second Ctrl-C kills the process immediately.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code) // os.Exit skips deferred calls, hence the explicit stop()
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("dupfind", flag.ContinueOnError)
	fl.SetOutput(stderr)
	minSize := fl.Int64("min-size", 1, "ignore files smaller than `BYTES`")
	asJSON := fl.Bool("json", false, "print groups as JSON")
	workers := fl.Int("workers", 0, "hashing goroutines (0 = one per CPU)")
	timeout := fl.Duration("timeout", 0, "give up after `DURATION` (e.g. 30s; 0 = never)")
	showProgress := fl.Bool("progress", false, "show live progress on stderr")
	fl.Usage = func() {
		fmt.Fprintln(stderr, "usage: dupfind [flags] [DIR]")
		fl.PrintDefaults()
	}
	if err := fl.Parse(args); err != nil {
		return 2 // the flag package already printed the problem
	}
	if fl.NArg() > 1 {
		fl.Usage()
		return 2
	}
	root := "."
	if fl.NArg() == 1 {
		root = fl.Arg(0)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		fmt.Fprintf(stderr, "dupfind: %s is not a directory\n", root)
		return 2
	}

	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout) // a child context
		defer cancel()                                   // always release its timer
	}
	opts := dupfind.Options{MinSize: *minSize, Workers: *workers, Progress: new(dupfind.Progress)}
	stopProgress := func() {}
	if *showProgress {
		stopProgress = startProgress(stderr, opts.Progress, 200*time.Millisecond)
	}

	res, err := dupfind.Find(ctx, os.DirFS(root), opts)
	stopProgress() // not deferred: the line must be cleared before we print
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(stderr, "dupfind: interrupted")
		return 130 // the shell convention: 128 + SIGINT(2)
	case errors.Is(err, context.DeadlineExceeded):
		fmt.Fprintf(stderr, "dupfind: gave up after %v\n", *timeout)
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "dupfind:", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		groups := res.Groups
		if groups == nil {
			groups = []dupfind.Group{} // encode as [] rather than null
		}
		if err := enc.Encode(groups); err != nil {
			fmt.Fprintln(stderr, "dupfind:", err)
			return 1
		}
	} else {
		var wasted int64
		for _, g := range res.Groups {
			wasted += g.Wasted()
			fmt.Fprintf(stdout, "%d copies of %s (%s wasted, sha256 %s)\n",
				len(g.Paths), formatBytes(g.Size), formatBytes(g.Wasted()), g.Hash[:12])
			for _, p := range g.Paths {
				fmt.Fprintf(stdout, "  %s\n", p)
			}
		}
		fmt.Fprintf(stderr, "%d files scanned, %d groups, %s wasted, %s hashed\n",
			res.FilesScanned, len(res.Groups), formatBytes(wasted), formatBytes(res.BytesHashed))
	}

	for _, err := range res.Errors {
		fmt.Fprintln(stderr, "dupfind: warning:", err)
	}
	if len(res.Errors) > 0 {
		return 1
	}
	return 0
}

// formatBytes renders a size with binary units: 1536 -> "1.5 KiB".
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// startProgress prints the counters every interval until the returned
// function is called. That function waits for the printing goroutine to
// finish, so nothing is written to w after it returns.
func startProgress(w io.Writer, p *dupfind.Progress, interval time.Duration) (stop func()) {
	done := make(chan struct{}) // carries no data: closing it is the signal
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				fmt.Fprintf(w, "\r%d files, %s hashed ", p.FilesSeen.Load(), formatBytes(p.BytesHashed.Load()))
			case <-done:
				fmt.Fprint(w, "\r\033[K") // clear the progress line
				return
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}
