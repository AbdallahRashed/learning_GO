package kvstore

import (
	"fmt"
	"testing"
)

// What does durability cost? go test -run '^$' -bench Set ./05-kvstore
func BenchmarkSet(b *testing.B) {
	value := make([]byte, 100)
	for _, sync := range []bool{false, true} {
		b.Run(fmt.Sprintf("sync=%v", sync), func(b *testing.B) {
			s, err := Open(b.TempDir(), Options{Sync: sync})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			i := 0
			for b.Loop() {
				i++
				s.Set([]byte(fmt.Sprintf("key%d", i%10000)), value)
			}
		})
	}
}

// Parallel reads: run with -cpu to vary the number of goroutines.
//
//	go test -run '^$' -bench ParallelGet -cpu 1,2,4,8,16 ./05-kvstore
func BenchmarkParallelGet(b *testing.B) {
	s, err := Open(b.TempDir(), Options{CompactionThreshold: -1})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	const keys = 10000
	value := make([]byte, 100)
	for i := range keys {
		s.Set([]byte(fmt.Sprintf("key%d", i)), value)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		key := make([]byte, 0, 16)
		i := 0
		for pb.Next() {
			i += 7919
			key = fmt.Appendf(key[:0], "key%d", i%keys)
			if _, err := s.Get(key); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
