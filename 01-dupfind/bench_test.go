package dupfind

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
)

// makeTree writes `files` files of `size` bytes into dir; every other
// file is a copy of its predecessor, so half of them are duplicates.
func makeTree(tb testing.TB, dir string, files, size int) {
	tb.Helper()
	rng := rand.New(rand.NewPCG(7, 7))
	data := make([]byte, size)
	for i := range files {
		if i%2 == 0 {
			for j := range data {
				data[j] = byte(rng.Uint32())
			}
		}
		path := filepath.Join(dir, fmt.Sprintf("d%d", i%10), fmt.Sprintf("f%d", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			tb.Fatal(err)
		}
	}
}

// go test -run '^$' -bench Find -benchmem ./01-dupfind
func BenchmarkFind(b *testing.B) {
	dir := b.TempDir()
	makeTree(b, dir, 200, 512<<10) // 100 MiB, same size: all fully hashed
	fsys := os.DirFS(dir)
	for _, workers := range []int{1, 2, 4, 8, 16} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			b.SetBytes(200 * (512 << 10)) // report MB/s
			for b.Loop() {                // Go 1.24: replaces for i := 0; i < b.N; i++
				res, err := Find(context.Background(), fsys, Options{Workers: workers})
				if err != nil || len(res.Groups) != 100 {
					b.Fatalf("err %v, %d groups", err, len(res.Groups))
				}
			}
		})
	}
}
