package kvstore

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func appendRaw(t *testing.T, dir string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, logName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Write(b)
}

func twoKeys(t *testing.T, dir string) int64 {
	s := open(t, dir)
	set(t, s, "a", "1")
	set(t, s, "b", "2")
	n := s.Stats().LogBytes
	s.Close()
	return n
}

func TestTornTailsAreRepaired(t *testing.T) {
	torn := encode(record{key: []byte("c"), value: []byte("never completed")})
	badCRC := encode(record{key: []byte("c"), value: []byte("3")})
	badCRC[len(badCRC)-1] ^= 0xFF
	for name, tail := range map[string][]byte{
		"partial record":           torn[:7],
		"zeros (unwritten blocks)": make([]byte, 4096),
		"last record bad checksum": badCRC,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			good := twoKeys(t, dir)
			appendRaw(t, dir, tail)
			s := open(t, dir)
			if r := s.Recovery(); r.Records != 2 || r.TruncatedBytes != int64(len(tail)) {
				t.Fatalf("recovery %+v", r)
			}
			if info, _ := os.Stat(filepath.Join(dir, logName)); info.Size() != good {
				t.Fatalf("file is %d bytes, want %d", info.Size(), good)
			}
			set(t, s, "c", "3") // and it's writable again
		})
	}
}

func TestBadRecordFollowedByDataIsCorruption(t *testing.T) {
	dir := t.TempDir()
	twoKeys(t, dir)
	bad := encode(record{key: []byte("c"), value: []byte("3")})
	bad[len(bad)-1] ^= 0xFF
	appendRaw(t, dir, bad)
	appendRaw(t, dir, encode(record{key: []byte("d"), value: []byte("4")})) // a crash can't write after a torn record
	if _, err := Open(dir, Options{}); err == nil || !strings.Contains(err.Error(), "corrupt log") {
		t.Fatalf("err = %v", err)
	}
}

// A crash at every byte of the log must leave a store that opens and
// equals the state after the last completed operation.
func TestCrashAtEveryByte(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	model := map[string]string{}
	type checkpoint struct {
		end  int64
		want map[string]string
	}
	points := []checkpoint{{0, map[string]string{}}}
	for i := range 40 {
		key := fmt.Sprintf("k%d", i%7)
		if _, ok := model[key]; ok && i%5 == 4 {
			s.Remove([]byte(key))
			delete(model, key)
		} else {
			v := fmt.Sprintf("value %d %s", i, strings.Repeat("x", i))
			set(t, s, key, v)
			model[key] = v
		}
		points = append(points, checkpoint{s.Stats().LogBytes, maps.Clone(model)})
	}
	s.Close()
	log, _ := os.ReadFile(filepath.Join(dir, logName))

	for cut := int64(0); cut <= int64(len(log)); cut++ {
		crashed := t.TempDir()
		os.WriteFile(filepath.Join(crashed, logName), log[:cut], 0o644)
		s, err := Open(crashed, Options{})
		if err != nil {
			t.Fatalf("crash at byte %d: %v", cut, err)
		}
		i := len(points) - 1
		for points[i].end > cut {
			i--
		}
		if got := contents(t, s); !maps.Equal(got, points[i].want) {
			t.Fatalf("crash at byte %d: %v, want %v", cut, got, points[i].want)
		}
		if s.Recovery().TruncatedBytes != cut-points[i].end {
			t.Fatalf("crash at byte %d: truncated %d", cut, s.Recovery().TruncatedBytes)
		}
		s.Close()
	}
}

func TestSyncOption(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	set(t, s, "k", "v")
	s.Close()
	if v, _ := get(t, open(t, dir), "k"); v != "v" {
		t.Fatal("lost")
	}
}
