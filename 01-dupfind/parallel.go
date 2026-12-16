package dupfind

import (
	"context"
	"sync"
)

// mapParallel calls fn on every item using `workers` goroutines and
// returns the results in input order.
//
//	           ┌─► worker ─┐
//	jobs chan ─┼─► worker ─┼─► results[i] (each index written by exactly one worker)
//	 (indexes) └─► worker ─┘
//
// Why this is race-free without a mutex: different elements of a slice
// are different memory locations, and each index is sent on the channel
// exactly once, so no two goroutines ever write the same element.
// wg.Wait() then makes every write visible to the caller ("happens
// before", in the Go memory model).
//
// If ctx is cancelled, no new items are started, items already running
// are expected to notice ctx themselves, and ctx.Err() is returned. It
// always waits for its workers before returning: no goroutine outlives
// the call.
func mapParallel[T, R any](ctx context.Context, items []T, workers int, fn func(context.Context, T) R) ([]R, error) {
	results := make([]R, len(items))
	jobs := make(chan int) // unbuffered: each send waits for a free worker
	var wg sync.WaitGroup
	for range min(workers, len(items)) {
		wg.Go(func() { // Go 1.25: Add(1) + go func() { defer Done() ... }
			for i := range jobs { // ends when jobs is closed and drained
				results[i] = fn(ctx, items[i])
			}
		})
	}
feed:
	for i := range items {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed // a plain `break` would only leave the select
		}
	}
	close(jobs)
	wg.Wait()
	return results, ctx.Err()
}
