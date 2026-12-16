// Command gcdemo measures the garbage collector's trade-off between CPU
// and memory. It keeps a long-lived heap of linked nodes (which the GC
// must scan on every cycle) and allocates short-lived garbage on top.
//
//	go build -o bin/gcdemo ./03-memlab/cmd/gcdemo
//	GOGC=100 /usr/bin/time -f '%M KB max RSS' bin/gcdemo
//	GOGC=off GOMEMLIMIT=1GiB bin/gcdemo
//	GODEBUG=gctrace=1 bin/gcdemo        # one line per GC cycle
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"time"
)

// node is 64 bytes and contains a pointer, so the GC has to follow it.
type node struct {
	next    *node
	payload [56]byte
}

func main() {
	liveMiB := flag.Int("live", 256, "long-lived heap, in MiB of linked nodes")
	garbageMiB := flag.Int("garbage", 8192, "short-lived garbage to allocate in total, in MiB")
	shape := flag.String("shape", "slice", "live heap shape: slice (of pointers) or list (linked)")
	flag.Parse()

	// The same nodes, reachable two ways:
	//  - slice: a []*node. The GC splits a big pointer array between its
	//    mark workers, so marking runs on every core.
	//  - list: each node only via the previous one. Marking is one long
	//    pointer chase that a single worker must follow, cache miss after
	//    cache miss.
	n := *liveMiB << 20 / 64
	var head *node
	var nodes []*node
	switch *shape {
	// Each node gets a non-zero byte. Fresh memory from the OS is already
	// zero, so an all-zero node is never written, its page is never
	// faulted in, and RSS would not count it (a bug in the first version
	// of this demo: 185 MB RSS for a 256 MiB heap).
	case "list":
		for i := range n {
			head = &node{next: head, payload: [56]byte{byte(i)}}
		}
	case "slice":
		nodes = make([]*node, n)
		for i := range nodes {
			nodes[i] = &node{payload: [56]byte{byte(i)}}
		}
	default:
		fmt.Fprintln(os.Stderr, "gcdemo: -shape must be slice or list")
		os.Exit(2)
	}

	start := time.Now()
	before := read()
	var ring [1024][]byte // the last 1024 allocations stay live briefly
	for i := range *garbageMiB << 20 / 4096 {
		ring[i%len(ring)] = make([]byte, 4096)
	}
	elapsed := time.Since(start)
	after := read()
	runtime.KeepAlive(head)
	runtime.KeepAlive(nodes)
	runtime.KeepAlive(&ring)

	gcCPU := after.gcCPU - before.gcCPU
	totalCPU := after.totalCPU - before.totalCPU
	fmt.Printf("%-5s GOGC=%-4s GOMEMLIMIT=%-7s  time %7v  GC cycles %3d  GC share of CPU %5.1f%%\n",
		*shape, env("GOGC", "100"), env("GOMEMLIMIT", "off"), elapsed.Round(time.Millisecond),
		after.cycles-before.cycles, 100*gcCPU/totalCPU)
}

type snapshot struct {
	cycles          uint64
	gcCPU, totalCPU float64
}

// runtime/metrics is the stable, documented interface to runtime
// statistics (runtime.ReadMemStats is older and stops the world).
func read() snapshot {
	samples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/user:cpu-seconds"},
	}
	metrics.Read(samples)
	s := snapshot{
		cycles: samples[0].Value.Uint64(),
		gcCPU:  samples[1].Value.Float64(),
	}
	s.totalCPU = s.gcCPU + samples[2].Value.Float64() // GC work + our own code
	return s
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
