package arena

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"
)

const treeSize = 4 << 20 // 4M nodes

func TestTreesAgree(t *testing.T) {
	const n = 1000
	if a, b := BuildPtrTree(n).Sum(), BuildIdxTree(n).Sum(); a != b || a != n*(n-1)/2 {
		t.Fatalf("sums %d, %d", a, b)
	}
}

// One full GC cycle (runtime.GC blocks until it's done) with a 4M-node
// tree alive. The pointer tree must be marked node by node; the index
// tree is a single pointer-free allocation that the GC never looks inside.
//
//	go test -run '^$' -bench GC ./03-memlab/arena
func BenchmarkGCWithLiveTree(b *testing.B) {
	b.Run("pointers", func(b *testing.B) {
		tree := BuildPtrTree(treeSize)
		runtime.GC()
		for b.Loop() {
			runtime.GC()
		}
		runtime.KeepAlive(tree)
	})
	b.Run("indexes", func(b *testing.B) {
		tree := BuildIdxTree(treeSize)
		runtime.GC()
		for b.Loop() {
			runtime.GC()
		}
		runtime.KeepAlive(tree)
	})
}

func BenchmarkBuild(b *testing.B) {
	b.Run("pointers", func(b *testing.B) {
		for b.Loop() {
			BuildPtrTree(treeSize)
		}
	})
	b.Run("indexes", func(b *testing.B) {
		for b.Loop() {
			BuildIdxTree(treeSize)
		}
	})
}

func TestSlab(t *testing.T) {
	var s Slab[string]
	a := s.Alloc("a")
	b := s.Alloc("b")
	if v, ok := s.Get(a); !ok || v != "a" {
		t.Fatalf("Get(a) = %q, %v", v, ok)
	}
	if !s.Free(a) || s.Free(a) {
		t.Fatal("Free should succeed once, then report the handle as stale")
	}
	c := s.Alloc("c") // reuses a's slot, with a new generation
	if c.index != a.index || c.gen == a.gen {
		t.Fatalf("slot not reused with a new generation: a=%+v c=%+v", a, c)
	}
	// The classic use-after-free: an old handle to a reused slot. In C++
	// it would read "c" (or garbage); here it's detected.
	if v, ok := s.Get(a); ok {
		t.Fatalf("stale handle read %q", v)
	}
	if s.Set(a, "oops") {
		t.Fatal("stale handle wrote")
	}
	if v, _ := s.Get(c); v != "c" || s.Len() != 2 {
		t.Fatalf("c = %q, len %d", v, s.Len())
	}
	_ = b
}

// Free zeroes the slot, so whatever the value referenced can be collected.
// Forgetting to zero is a classic leak in pools and free lists in Go.
func TestFreeReleasesReferencedMemory(t *testing.T) {
	var s Slab[*[1 << 20]byte]
	big := new([1 << 20]byte)
	wp := weak.Make(big)
	h := s.Alloc(big)
	big = nil
	s.Free(h)
	for range 50 {
		runtime.GC()
		if wp.Value() == nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the freed slot still keeps its value alive")
}

// Why Slab.Get returns a copy and not a pointer.
func TestPointerIntoGrowingSliceGoesStale(t *testing.T) {
	s := make([]int, 1) // len 1, cap 1: full
	p := &s[0]
	s = append(s, 2) // no room: append copies to a new, bigger array
	*p = 42          // writes the OLD array, which the GC keeps alive for p
	if s[0] == 42 {
		t.Fatal("expected the write to be lost")
	}
	// C++: p dangles after the vector reallocates, and the write is UB.
	// Rust: `s.push(2)` doesn't compile while p borrows s.
	// Go: memory-safe, but the write is silently lost.
}

// rssBytes reads the resident set size from /proc (Linux).
func rssBytes(t *testing.T) int64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Skip("no /proc:", err)
	}
	var size, resident int64
	if _, err := fmt.Sscan(string(data), &size, &resident); err != nil {
		t.Fatal(err)
	}
	return resident * int64(os.Getpagesize())
}

func heapAlloc() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func TestOffHeapIsInvisibleToTheGCAndLazy(t *testing.T) {
	const n = 256 << 20 / 8 // 256 MiB of uint64
	heapBefore, rssBefore := heapAlloc(), rssBytes(t)
	o, err := NewOffHeap(n)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Free()

	if grew := rssBytes(t) - rssBefore; grew > 16<<20 {
		t.Errorf("RSS grew %d MiB before touching anything; mmap should be lazy", grew>>20)
	}
	words := o.Words
	for i := 0; i < n; i += 512 { // one write per 4 KiB page
		words[i] = uint64(i)
	}
	rssGrew := rssBytes(t) - rssBefore
	heapGrew := heapAlloc() - heapBefore
	t.Logf("after touching every page: RSS +%d MiB, Go heap +%d KiB", rssGrew>>20, heapGrew>>10)
	if rssGrew < 200<<20 || heapGrew > 4<<20 {
		t.Errorf("RSS +%d MiB, heap +%d KiB", rssGrew>>20, heapGrew>>10)
	}
}

// Using off-heap memory after Free kills the process: there's no panic to
// recover from. The test re-runs its own binary as a child process that
// does the bad access, and checks how the child died.
func TestUseAfterFreeCrashes(t *testing.T) {
	if os.Getenv("ARENA_CRASH_CHILD") == "1" {
		o, _ := NewOffHeap(1024)
		words := o.Words // a copy of the slice header survives Free
		o.Free()
		words[0] = 1 // the page is unmapped: SIGSEGV
		os.Exit(0)   // not reached
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUseAfterFreeCrashes$")
	cmd.Env = append(os.Environ(), "ARENA_CRASH_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("child survived a write to unmapped memory")
	}
	if !strings.Contains(string(out), "unexpected fault address") {
		t.Fatalf("child output:\n%s", out)
	}
	t.Logf("child: %s", firstLine(string(out)))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
