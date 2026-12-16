package dupfind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// cancelFS calls cancel the nth time `trigger` is opened: a
// deterministic way to "press Ctrl-C" at an exact point of the scan.
type cancelFS struct {
	fs.FS
	trigger string
	nth     int32
	opened  *atomic.Int32 // Open is called by several workers at once
	cancel  context.CancelFunc
}

func (c cancelFS) Open(name string) (fs.File, error) {
	if name == c.trigger && c.opened.Add(1) == c.nth {
		c.cancel()
	}
	return c.FS.Open(name)
}

// bigTree has 20 directories of 50 same-size files, all duplicates, and
// one 64 MiB file pair.
func bigTree() fstest.MapFS {
	fsys := fstest.MapFS{}
	for d := range 20 {
		for f := range 50 {
			fsys[fmt.Sprintf("d%02d/f%02d", d, f)] = &fstest.MapFile{Data: []byte("same content")}
		}
	}
	big := bytes.Repeat([]byte{1}, 64<<20)
	fsys["big1"] = &fstest.MapFile{Data: big}
	fsys["big2"] = &fstest.MapFile{Data: big}
	return fsys
}

// noLeaks fails the test if goroutines started after `before` are still
// running. Find waits for its goroutines, so there should be none.
func noLeaks(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true) // every goroutine's stack
			t.Fatalf("%d goroutines leaked:\n%s", runtime.NumGoroutine()-before, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		nth           int32
	}{
		{"during walk", "d05", 1}, // directories are opened to list them
		{"during prefix stage", "d10/f07", 1},
		{"before full read", "big1", 2}, // 1st open: prefix stage; 2nd: full hash
		{"never", "", 1},                // control: runs to completion
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			progress := new(Progress)
			fsys := cancelFS{FS: bigTree(), trigger: tc.trigger, nth: tc.nth, opened: new(atomic.Int32), cancel: cancel}

			res, err := Find(ctx, fsys, Options{Workers: 4, Progress: progress})

			noLeaks(t, before)
			if tc.trigger == "" {
				if err != nil || len(res.Groups) != 2 {
					t.Fatalf("err %v, groups %d", err, len(res.Groups))
				}
				return
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if res != nil {
				t.Errorf("partial result returned: %+v", res)
			}
			// Cancellation is checked before every read, so at most one
			// buffer per worker is read after it: nowhere near 2 x 64 MiB.
			if n := progress.BytesHashed.Load(); n > 1<<20 {
				t.Errorf("read %d bytes after cancelling", n)
			}
		})
	}
}

func TestAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := runtime.NumGoroutine()
	if _, err := Find(ctx, bigTree(), Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	noLeaks(t, before)
}

func TestDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := Find(ctx, bigTree(), Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}
