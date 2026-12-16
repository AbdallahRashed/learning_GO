package kvstore

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Errors returned by the Store.
var (
	ErrNotFound      = errors.New("key not found")
	ErrKeyTooLarge   = fmt.Errorf("key larger than %d bytes", MaxKeyLen)
	ErrValueTooLarge = fmt.Errorf("value larger than %d bytes", MaxValueLen)
	ErrClosed        = errors.New("store is closed")
	// ErrPoisoned: a write failed and could not be rolled back, so the
	// file and the index may disagree. Reopen the store to recover.
	ErrPoisoned = errors.New("an earlier write failed and could not be undone; reopen the store")
)

// CorruptError reports damage that a crash can't explain: a bad record
// followed by more data. It wraps the decode error, so
// errors.Is(err, ErrBadChecksum) works.
type CorruptError struct {
	Path   string
	Offset int64
	Err    error
}

func (e *CorruptError) Error() string {
	return fmt.Sprintf("corrupt log %s at offset %d: %v", e.Path, e.Offset, e.Err)
}

func (e *CorruptError) Unwrap() error { return e.Err }

// Options for Open. The zero value is a sensible default.
type Options struct {
	// Sync makes every Set and Remove call fsync before returning: the
	// write then survives a power cut, not just a crash of this process.
	// It costs a disk round trip per write.
	Sync bool
}

// Recovery is what Open found and repaired.
type Recovery struct {
	Records        int   // valid records replayed
	TruncatedBytes int64 // torn tail cut off the end of the log
}

// Stats is a snapshot of the store's size.
type Stats struct {
	Keys       int   `json:"keys"`
	LogBytes   int64 `json:"log_bytes"`
	StaleBytes int64 `json:"stale_bytes"` // overwritten values and tombstones
}

// valuePos says where a key's current value is in the log.
type valuePos struct {
	recordLen int64 // for stale-byte accounting
	valueOff  int64
	valueLen  uint32
}

// Store is a persistent key-value store in one directory. Its methods
// are safe for concurrent use.
//
// Rust's kvs (8a) could take &mut self for writes and let the compiler
// enforce one writer. Go has no &mut: any goroutine holding a *Store may
// call any method, so the Store must protect itself, from the first
// version on. Here one Mutex guards everything; step 5b splits it.
type Store struct {
	mu       sync.Mutex
	path     string
	f        *os.File // O_APPEND for writes; ReadAt (pread) for reads
	opts     Options
	index    map[string]valuePos // string keys: Go maps can't key on []byte
	writePos int64
	stale    int64
	recovery Recovery
	poisoned bool
	closed   bool
}

const logName = "data.log"

// Open opens (or creates) the store in dir, replays the log to rebuild
// the index, and cuts off a torn tail left by a crash.
func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, logName)
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		// A new file's name lives in the directory: without this fsync, a
		// power cut can lose the file even though its data was synced.
		if err := syncDir(dir); err != nil {
			f.Close()
			return nil, err
		}
	}
	s := &Store{path: path, f: f, opts: opts, index: make(map[string]valuePos)}
	if err := s.replay(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

// replay rebuilds the index. A bad record at the very end is what a crash
// mid-append leaves behind: it is cut off. A bad record followed by more
// data can't come from a crash (we only append): that's corruption.
func (s *Store) replay() error {
	info, err := s.f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	// A SectionReader reads with ReadAt: it has its own position and
	// doesn't disturb the file's.
	r := bufio.NewReaderSize(io.NewSectionReader(s.f, 0, size), 64<<10)
	var off int64
	for {
		rec, n, err := readRecord(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, ErrTruncated) || errors.Is(err, ErrBadChecksum) || errors.Is(err, ErrBadLength) {
				torn, zerr := isTornTail(s.f, err, off, n, size)
				if zerr != nil {
					return zerr
				}
				if torn {
					if err := s.f.Truncate(off); err != nil {
						return err
					}
					if err := s.f.Sync(); err != nil { // or a second crash brings the garbage back
						return err
					}
					s.recovery.TruncatedBytes = size - off
					break
				}
				return &CorruptError{Path: s.path, Offset: off, Err: err}
			}
			return err // an I/O error, not a format problem
		}
		s.apply(rec, off, n)
		s.recovery.Records++
		off += n
	}
	s.writePos = off
	return nil
}

// isTornTail: can the bad record at off be explained by a crash?
//   - ErrTruncated: the file ends inside the record.
//   - ErrBadChecksum on the *last* record: the file grew, but not all of
//     the new pages reached the disk.
//   - only zeros from off to the end: the size was updated, the data
//     blocks never written.
func isTornTail(f *os.File, err error, off, n, size int64) (bool, error) {
	switch {
	case errors.Is(err, ErrTruncated):
		return true, nil
	case errors.Is(err, ErrBadChecksum) && off+n == size:
		return true, nil
	}
	buf := make([]byte, 64<<10)
	for pos := off; pos < size; {
		chunk := buf[:min(int64(len(buf)), size-pos)]
		if _, err := f.ReadAt(chunk, pos); err != nil {
			return false, err
		}
		for _, b := range chunk {
			if b != 0 {
				return false, nil
			}
		}
		pos += int64(len(chunk))
	}
	return true, nil
}

// apply updates the index for a record at off. Caller holds mu.
func (s *Store) apply(rec record, off, n int64) {
	old, existed := s.index[string(rec.key)]
	if rec.tombstone {
		delete(s.index, string(rec.key))
		s.stale += n // a tombstone is never live data
	} else {
		s.index[string(rec.key)] = valuePos{
			recordLen: n,
			valueOff:  off + headerLen + int64(len(rec.key)),
			valueLen:  uint32(len(rec.value)),
		}
	}
	if existed {
		s.stale += old.recordLen
	}
}

// append writes one record. Caller holds mu.
func (s *Store) append(rec record) error {
	switch {
	case s.closed:
		return ErrClosed
	case s.poisoned:
		return ErrPoisoned
	}
	buf := appendRecord(make([]byte, 0, rec.encodedLen()), rec)
	_, err := s.f.Write(buf) // os.File.Write loops until all bytes are written or an error
	if err == nil && s.opts.Sync {
		err = s.f.Sync()
	}
	if err != nil {
		// Part of the record may be in the file: cut it off so the file
		// matches writePos again. If even that fails, refuse further writes.
		if s.f.Truncate(s.writePos) != nil {
			s.poisoned = true
		}
		return err
	}
	s.apply(rec, s.writePos, int64(len(buf)))
	s.writePos += int64(len(buf))
	return nil
}

// Set stores value under key, replacing any previous value.
func (s *Store) Set(key, value []byte) error {
	if len(key) > MaxKeyLen {
		return ErrKeyTooLarge
	}
	if len(value) > MaxValueLen {
		return ErrValueTooLarge
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.append(record{key: key, value: value})
}

// Get returns key's current value, or ErrNotFound.
func (s *Store) Get(key []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	pos, ok := s.index[string(key)] // no allocation: the compiler optimises m[string(b)]
	if !ok {
		return nil, ErrNotFound
	}
	value := make([]byte, pos.valueLen)
	if _, err := s.f.ReadAt(value, pos.valueOff); err != nil { // pread(2)
		return nil, err
	}
	return value, nil
}

// Remove deletes key, or returns ErrNotFound.
func (s *Store) Remove(key []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	// Check and append under one lock: two concurrent Removes of the same
	// key must not both succeed (the TOCTOU race from Rust's kvs 8c).
	if _, ok := s.index[string(key)]; !ok {
		return ErrNotFound
	}
	return s.append(record{key: key, tombstone: true})
}

// Keys returns every key, unordered (a snapshot).
func (s *Store) Keys() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([][]byte, 0, len(s.index))
	for k := range s.index {
		keys = append(keys, []byte(k))
	}
	return keys
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{Keys: len(s.index), LogBytes: s.writePos, StaleBytes: s.stale}
}

func (s *Store) Recovery() Recovery { return s.recovery } // set once by Open

// Sync forces everything written so far to stable storage.
func (s *Store) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Sync()
}

// Close closes the log. There's no destructor in Go: a Store that is
// never closed keeps its file descriptor until the GC finds the *os.File
// unreachable (os.File has a cleanup that closes it), which may be never.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
