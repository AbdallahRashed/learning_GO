package pool

import (
	"runtime"
	"testing"
)

// use touches the buffer like real work would (and keeps it alive).
func use(b *[]byte) {
	(*b)[0]++
	(*b)[BufSize-1]++
}

func BenchmarkBuffers(b *testing.B) {
	report := func(b *testing.B, f func()) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		b.RunParallel(func(pb *testing.PB) { // GOMAXPROCS goroutines
			for pb.Next() {
				f()
			}
		})
		runtime.ReadMemStats(&after)
		// A custom column: GC cycles per million operations.
		b.ReportMetric(float64(after.NumGC-before.NumGC)/float64(b.N)*1e6, "GCs/Mop")
	}
	b.Run("alloc", func(b *testing.B) {
		report(b, func() { use(Alloc()) })
	})
	b.Run("chan-pool", func(b *testing.B) {
		p := NewChanPool(64)
		report(b, func() { buf := p.Get(); use(buf); p.Put(buf) })
	})
	b.Run("sync.Pool", func(b *testing.B) {
		p := NewSyncPool()
		report(b, func() { buf := p.Get(); use(buf); p.Put(buf) })
	})
}
