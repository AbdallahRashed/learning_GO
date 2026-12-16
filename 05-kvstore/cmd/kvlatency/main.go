// Command kvlatency repeats the experiment from learning_rust's kvs (8d):
// does slow blocking I/O in some requests delay the others?
//
// A server with Options{Sync: true} (an fsync per PUT), 4 clients sending
// PUTs as fast as they can, and a 5th client timing GETs of a missing key
// (no disk access at all). In Rust/tokio, running the engine directly on
// the async runtime pushed that GET from 26 µs to 5.9 ms (p50) until the
// calls were moved to spawn_blocking. Go has no such switch: run it with
// GOMAXPROCS=1 for the closest equivalent of tokio's single-threaded
// runtime.
//
//	go run ./05-kvstore/cmd/kvlatency
//	GOMAXPROCS=1 go run ./05-kvstore/cmd/kvlatency
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AbdallahRashed/learning_GO/05-kvstore"
)

func main() {
	dir, err := os.MkdirTemp(".", "kvlatency-") // on the real disk: fsync must cost something
	check(err)
	defer os.RemoveAll(dir)
	store, err := kvstore.Open(dir, kvstore.Options{Sync: true, CompactionThreshold: -1})
	check(err)
	defer store.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	go http.Serve(ln, kvstore.Handler(store))
	base := "http://" + ln.Addr().String()

	// The default Transport keeps only 2 idle connections per host: with
	// 5 clients, connections would be closed and re-dialled constantly.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}

	var puts atomic.Int64
	for w := range 4 {
		go func() {
			for i := 0; ; i++ {
				req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/keys/w%d-%d", base, w, i%100), strings.NewReader("value"))
				resp, err := client.Do(req)
				check(err)
				resp.Body.Close()
				puts.Add(1)
			}
		}()
	}
	time.Sleep(300 * time.Millisecond) // let the writers get going

	lat := make([]time.Duration, 0, 500)
	start := puts.Load()
	t0 := time.Now()
	for range cap(lat) {
		t := time.Now()
		resp, err := client.Get(base + "/keys/missing")
		check(err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		lat = append(lat, time.Since(t))
	}
	rate := float64(puts.Load()-start) / time.Since(t0).Seconds()
	slices.Sort(lat)
	fmt.Printf("GOMAXPROCS=%-2d  GET (no I/O) while 4 clients fsync: p50 %v  p99 %v  max %v   (%.0f fsynced PUTs/s, %s OS threads)\n",
		runtime.GOMAXPROCS(0), lat[len(lat)/2].Round(time.Microsecond), lat[len(lat)*99/100].Round(time.Microsecond),
		lat[len(lat)-1].Round(time.Microsecond), rate, osThreads())
}

// osThreads reads the process's thread count from /proc (Linux). With
// GOMAXPROCS=1 there is still more than one: a goroutine blocked in a
// system call keeps its OS thread, and the runtime runs the other
// goroutines on another one.
func osThreads() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "?"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if n, ok := strings.CutPrefix(line, "Threads:"); ok {
			return strings.TrimSpace(n)
		}
	}
	return "?"
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "kvlatency:", err)
		os.Exit(1)
	}
}
