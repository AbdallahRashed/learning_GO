package kvstore

import (
	"bytes"
	"errors"
	"hash/crc32"
	"io"
	"runtime"
	"testing"
)

func encode(rs ...record) []byte {
	var b []byte
	for _, r := range rs {
		b = appendRecord(b, r)
	}
	return b
}

func TestRecordRoundTrip(t *testing.T) {
	set := record{key: []byte("k"), value: []byte("value")}
	del := record{key: []byte("k"), tombstone: true}
	r := bytes.NewReader(encode(set, del))
	got, n, err := readRecord(r)
	if err != nil || !bytes.Equal(got.key, set.key) || !bytes.Equal(got.value, set.value) || n != set.encodedLen() {
		t.Fatalf("set: %+v %d %v", got, n, err)
	}
	got, _, err = readRecord(r)
	if err != nil || !got.tombstone || len(got.value) != 0 {
		t.Fatalf("tombstone: %+v %v", got, err)
	}
	if _, _, err := readRecord(r); err != io.EOF {
		t.Fatalf("want clean io.EOF, got %v", err)
	}
}

// The CRC table: Rust's kvs computed it with a const fn at compile time
// and checked "123456789" -> 0xCBF43926. Go's hash/crc32 ships the same
// table (and uses the CPU's CLMUL instructions on amd64).
func TestCRCMatchesTheRustImplementation(t *testing.T) {
	if got := crc32.ChecksumIEEE([]byte("123456789")); got != 0xCBF43926 {
		t.Fatalf("crc = %#x", got)
	}
}

func TestEveryTruncationIsDetected(t *testing.T) {
	b := encode(record{key: []byte("key"), value: []byte("value")})
	for cut := 1; cut < len(b); cut++ {
		if _, _, err := readRecord(bytes.NewReader(b[:cut])); !errors.Is(err, ErrTruncated) {
			t.Errorf("cut at %d: %v", cut, err)
		}
	}
}

func TestEverySingleBitFlipIsDetected(t *testing.T) {
	b := encode(record{key: []byte("key"), value: []byte("value")})
	for i := range b {
		for bit := range 8 {
			c := bytes.Clone(b)
			c[i] ^= 1 << bit
			if _, _, err := readRecord(bytes.NewReader(c)); err == nil {
				t.Errorf("flip %d:%d accepted", i, bit)
			}
		}
	}
}

func TestHugeLengthIsRejectedBeforeAllocating(t *testing.T) {
	hdr := make([]byte, headerLen)
	hdr[4], hdr[5], hdr[6], hdr[7] = 0xFF, 0xFF, 0xFF, 0x7F // key_len = 2 GiB
	if _, _, err := readRecord(bytes.NewReader(hdr)); !errors.Is(err, ErrBadLength) {
		t.Fatalf("err = %v", err)
	}
	// Count bytes, not allocations: there are two small ones (the
	// bytes.Reader, and the 12-byte header, which escapes because it's
	// passed to an interface method, io.Reader.Read). What matters is that
	// the 2 GiB is never allocated.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 100 {
		readRecord(bytes.NewReader(hdr))
	}
	runtime.ReadMemStats(&after)
	if perCall := (after.TotalAlloc - before.TotalAlloc) / 100; perCall > 1024 {
		t.Errorf("%d bytes allocated per rejected header", perCall)
	}
}
