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
