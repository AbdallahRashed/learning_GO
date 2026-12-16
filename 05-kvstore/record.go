// Package kvstore is a log-structured key-value store in the Bitcask
// style: an append-only log on disk is the only copy of the data, and an
// in-memory map points every key at its latest value in the log.
//
// The on-disk format is byte-for-byte the one of learning_rust's kvs, so
// the two implementations can read each other's files.
package kvstore

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
)

// Record layout, all integers little-endian:
//
//	┌───────────┬─────────────┬───────────────┬───────────┬─────────────┐
//	│ crc32 u32 │ key_len u32 │ value_len u32 │ key bytes │ value bytes │
//	└───────────┴─────────────┴───────────────┴───────────┴─────────────┘
//	value_len == 0xFFFFFFFF: tombstone ("key was removed"), no value bytes
//	the CRC (IEEE, as in zlib) covers everything after itself
const (
	headerLen = 12
	tombstone = math.MaxUint32
)

// Limits are checked on write and on read: a corrupted length field must
// not make us allocate gigabytes.
const (
	MaxKeyLen   = 64 << 10
	MaxValueLen = 64 << 20
)

// Why a record couldn't be decoded. Sentinel errors, compared with
// errors.Is: the Go counterpart of a Rust error enum without data.
var (
	ErrTruncated   = errors.New("record truncated: the file ends inside it")
	ErrBadChecksum = errors.New("checksum mismatch")
	ErrBadLength   = errors.New("implausible length")
)

type record struct {
	key, value []byte
	tombstone  bool
}

func (r record) encodedLen() int64 {
	return headerLen + int64(len(r.key)) + int64(len(r.value))
}

// appendRecord encodes r onto dst (the append-style API of
// encoding/binary, Go 1.19: no intermediate buffers).
func appendRecord(dst []byte, r record) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0) // CRC placeholder
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(r.key)))
	vlen := uint32(len(r.value))
	if r.tombstone {
		vlen = tombstone
	}
	dst = binary.LittleEndian.AppendUint32(dst, vlen)
	dst = append(dst, r.key...)
	dst = append(dst, r.value...)
	binary.LittleEndian.PutUint32(dst[start:], crc32.ChecksumIEEE(dst[start+4:]))
	return dst
}

// readRecord decodes the next record. It returns io.EOF at a clean end
// of file (exactly between records), and n, the record's size, even for
// a checksum failure, so the caller knows where the bad record ends.
func readRecord(r io.Reader) (rec record, n int64, err error) {
	var hdr [headerLen]byte
	// io.ReadFull already makes the distinction we need: io.EOF if it read
	// nothing (clean end), io.ErrUnexpectedEOF if it read part (torn
	// record). Rust's read_exact doesn't, so kvs needed its own read_full.
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if err == io.EOF {
			return record{}, 0, io.EOF
		}
		if err == io.ErrUnexpectedEOF {
			return record{}, 0, ErrTruncated
		}
		return record{}, 0, err
	}
	crc := binary.LittleEndian.Uint32(hdr[0:])
	klen := binary.LittleEndian.Uint32(hdr[4:])
	vlen := binary.LittleEndian.Uint32(hdr[8:])

	// Never trust a length read from disk before allocating.
	if klen > MaxKeyLen {
		return record{}, 0, ErrBadLength
	}
	rec.tombstone = vlen == tombstone
	if rec.tombstone {
		vlen = 0
	} else if vlen > MaxValueLen {
		return record{}, 0, ErrBadLength
	}

	buf := make([]byte, int(klen)+int(vlen)) // key and value share one allocation
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return record{}, 0, ErrTruncated
		}
		return record{}, 0, err
	}
	n = headerLen + int64(len(buf))
	if crc32.Update(crc32.ChecksumIEEE(hdr[4:]), crc32.IEEETable, buf) != crc {
		return record{}, n, ErrBadChecksum
	}
	// Full slice expressions: appending to key must never overwrite value
	// (3a's aliasing lesson).
	rec.key, rec.value = buf[:klen:klen], buf[klen:]
	return rec, n, nil
}
