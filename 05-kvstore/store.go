package kvstore

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	// CompactionThreshold: compact automatically once this many stale
	// bytes have accumulated. 0 means the default (1 MiB); negative
	// disables automatic compaction.
	CompactionThreshold int64
}

// Recovery is what Open found and repaired.
type Recovery struct {
	Records        int   // valid records replayed
	TruncatedBytes int64 // torn tail cut off the end of the newest segment
}

// Stats is a snapshot of the store's size.
type Stats struct {
	Keys       int   `json:"keys"`
	LogBytes   int64 `json:"log_bytes"`
	StaleBytes int64 `json:"stale_bytes"` // overwritten values and tombstones
	Segments   int   `json:"segments"`
}

// valuePos says where a key's current value is.
type valuePos struct {
	gen       uint64 // which segment
	recordLen int64  // for stale-byte accounting
	valueOff  int64
	valueLen  uint32
}

// index is the in-memory half of the store.
type index struct {
	m     map[string]valuePos // string keys: Go maps can't key on []byte
	stale int64
}

func newIndex() index { return index{m: make(map[string]valuePos)} }

func (ix *index) apply(rec record, gen uint64, off, n int64) {
	old, existed := ix.m[string(rec.key)]
	if rec.tombstone {
		delete(ix.m, string(rec.key))
		ix.stale += n // a tombstone is never live data
	} else {
		ix.m[string(rec.key)] = valuePos{gen: gen, recordLen: n, valueOff: off + headerLen + int64(len(rec.key)), valueLen: uint32(len(rec.value))}
	}
	if existed {
		ix.stale += old.recordLen
	}
}

// writer is the append side.
type writer struct {
	f        *os.File
	gen      uint64
	pos      int64
	poisoned bool
}

// Store is a persistent key-value store in one directory, made of
// append-only segment files. Its methods are safe for concurrent use.
//
//	writeMu (Mutex)    one writer at a time: Set, Remove, Compact; guards w
//	mu      (RWMutex)  index + open segments: Get takes it shared (RLock),
//	                   writers take it exclusively only to publish changes
//
// Lock order is always writeMu, then mu.
type Store struct {
	dir      string
	opts     Options
	recovery Recovery

	writeMu sync.Mutex
	w       writer

	mu       sync.RWMutex
	ix       index
	segments map[uint64]*os.File // generation -> file, open for ReadAt
	total    int64
	closed   bool
}

// segmentPath names segments by generation, zero-padded so ls sorts
// them: "0000000001.log". The same names as Rust's kvs.
func segmentPath(dir string, gen uint64) string {
	return filepath.Join(dir, fmt.Sprintf("%010d.log", gen))
}

func listSegments(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var gens []uint64
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".log"); ok {
			if g, err := strconv.ParseUint(name, 10, 64); err == nil {
				gens = append(gens, g)
			}
		}
	}
	slices.Sort(gens)
	return gens, nil
}

func createSegment(dir string, gen uint64) (*os.File, error) {
	// O_EXCL: never clobber an existing segment.
	return os.OpenFile(segmentPath(dir, gen), os.O_RDWR|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o644)
}

// Open opens (or creates) the store in dir: it replays every segment in
// generation order and repairs a torn tail on the newest one.
func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	gens, err := listSegments(dir)
	if err != nil {
		return nil, err
	}
	if len(gens) == 0 {
		f, err := createSegment(dir, 1)
		if err != nil {
			return nil, err
		}
		f.Close()
		// A new file's name lives in the directory: without this fsync, a
		// power cut can lose the file even though its data was synced.
		if err := syncDir(dir); err != nil {
			return nil, err
		}
		gens = []uint64{1}
	}
	s := &Store{dir: dir, opts: opts, ix: newIndex(), segments: map[uint64]*os.File{}}
	active := gens[len(gens)-1]
	for _, gen := range gens {
		flag := os.O_RDONLY
		if gen == active {
			flag = os.O_RDWR | os.O_APPEND
		}
		f, err := os.OpenFile(segmentPath(dir, gen), flag, 0)
		if err != nil {
			s.closeAll()
			return nil, err
		}
		s.segments[gen] = f
		n, err := s.replay(f, gen, gen == active)
		if err != nil {
			s.closeAll()
			return nil, err
		}
		s.total += n
		if gen == active {
			s.w = writer{f: f, gen: gen, pos: n}
		}
	}
	return s, nil
}

// replay reads one segment into the index and returns its (repaired)
// length. A bad record at the end of the *newest* segment is what a crash
// mid-append leaves: it is cut off. Anything else is corruption.
func (s *Store) replay(f *os.File, gen uint64, active bool) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	// A SectionReader reads with ReadAt: it has its own position and
	// doesn't disturb the file's.
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var off int64
	for {
		rec, n, err := readRecord(r)
		if err == io.EOF {
			return off, nil
		}
		if err != nil {
			if !errors.Is(err, ErrTruncated) && !errors.Is(err, ErrBadChecksum) && !errors.Is(err, ErrBadLength) {
				return 0, err // an I/O error, not a format problem
			}
			if active {
				torn, zerr := isTornTail(f, err, off, n, size)
				if zerr != nil {
					return 0, zerr
				}
				if torn {
					if err := f.Truncate(off); err != nil {
						return 0, err
					}
					if err := f.Sync(); err != nil { // or a second crash brings the garbage back
						return 0, err
					}
					s.recovery.TruncatedBytes = size - off
					return off, nil
				}
			}
			return 0, &CorruptError{Path: f.Name(), Offset: off, Err: err}
		}
		s.ix.apply(rec, gen, off, n)
		s.recovery.Records++
		off += n
	}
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

// append writes one record and publishes it. Caller holds writeMu.
func (s *Store) append(rec record) error {
	if s.w.poisoned {
		return ErrPoisoned
	}
	buf := appendRecord(make([]byte, 0, rec.encodedLen()), rec)
	_, err := s.w.f.Write(buf) // O_APPEND; os.File.Write loops until done or error
	if err == nil && s.opts.Sync {
		err = s.w.f.Sync()
	}
	if err != nil {
		// Part of the record may be in the file: cut it off so the file
		// matches w.pos again. If even that fails, refuse further writes.
		if s.w.f.Truncate(s.w.pos) != nil {
			s.w.poisoned = true
		}
		return err
	}
	// Written first, published second: a reader never sees a position
	// whose bytes aren't in the file yet.
	s.mu.Lock()
	s.ix.apply(rec, s.w.gen, s.w.pos, int64(len(buf)))
	s.total += int64(len(buf))
	compact := s.opts.CompactionThreshold >= 0 && s.ix.stale >= cmp.Or(s.opts.CompactionThreshold, 1<<20)
	s.mu.Unlock()
	s.w.pos += int64(len(buf))
	if compact {
		return s.compactLocked()
	}
	return nil
}

func (s *Store) lockWriter() error {
	s.writeMu.Lock()
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		s.writeMu.Unlock()
		return ErrClosed
	}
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
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.append(record{key: key, value: value})
}

// Remove deletes key, or returns ErrNotFound.
func (s *Store) Remove(key []byte) error {
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	// Check and append under writeMu: two concurrent Removes of the same
	// key must not both succeed (the TOCTOU race from Rust's kvs 8c).
	s.mu.RLock()
	_, ok := s.ix.m[string(key)]
	s.mu.RUnlock()
	if !ok {
		return ErrNotFound
	}
	return s.append(record{key: key, tombstone: true})
}

// Get returns key's current value, or ErrNotFound.
//
// The read lock is held across the pread. Rust's kvs released it first
// and kept the file alive with an Arc<File> clone; in Go the equivalent
// would be relying on the GC to close replaced files someday. Holding a
// shared lock instead means compaction can close old segments as soon as
// it has swapped them out, because no reader can still be using them.
func (s *Store) Get(key []byte) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}
	pos, ok := s.ix.m[string(key)] // no allocation: the compiler optimises m[string(b)]
	if !ok {
		return nil, ErrNotFound
	}
	value := make([]byte, pos.valueLen)
	if _, err := s.segments[pos.gen].ReadAt(value, pos.valueOff); err != nil { // pread(2): safe concurrently
		return nil, err
	}
	return value, nil
}

// Compact rewrites every live value into a new segment and deletes the
// old ones, reclaiming the space of stale records. Writers wait; readers
// keep going until the brief swap.
func (s *Store) Compact() error {
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.compactLocked()
}

// compactLocked runs with writeMu held, so the index can't change. With
// current generation g it is crash-safe at every step:
//
//  1. fsync segment g, so sealed segments never have torn tails
//  2. write every live value to g+1, fsync it
//  3. create an empty active segment g+2, fsync the directory
//  4. swap the index and the segment map (exclusive lock)
//  5. close and delete the old segments, oldest first
//
// A crash before 4 leaves g+1 as the newest segment (maybe torn): it only
// holds copies of the latest values, so replaying it changes nothing. A
// crash during 5 leaves a suffix of the old segments: still the same
// contents, because a tombstone is never deleted before the older record
// it cancels.
func (s *Store) compactLocked() error {
	if s.w.poisoned {
		return ErrPoisoned
	}
	if err := s.w.f.Sync(); err != nil {
		return err
	}
	compactGen, activeGen := s.w.gen+1, s.w.gen+2

	s.mu.RLock()
	live := maps.Clone(s.ix.m)
	old := maps.Clone(s.segments)
	s.mu.RUnlock()

	compacted, newIx, size, err := writeCompacted(s.dir, compactGen, live, old)
	if err == nil {
		var active *os.File
		if active, err = createSegment(s.dir, activeGen); err == nil {
			if err = syncDir(s.dir); err == nil {
				s.mu.Lock()
				s.ix = newIx
				s.segments = map[uint64]*os.File{compactGen: compacted, activeGen: active}
				s.total = size
				s.mu.Unlock()
				s.w = writer{f: active, gen: activeGen}
				return deleteSegments(s.dir, old)
			}
			active.Close()
		}
		compacted.Close()
	}
	// Nothing points at the new files yet: remove them, so the next
	// compaction can reuse the generation numbers.
	os.Remove(segmentPath(s.dir, compactGen))
	os.Remove(segmentPath(s.dir, activeGen))
	return err
}

func writeCompacted(dir string, gen uint64, live map[string]valuePos, segs map[uint64]*os.File) (*os.File, index, int64, error) {
	f, err := createSegment(dir, gen)
	if err != nil {
		return nil, index{}, 0, err
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	ix := newIndex()
	var off int64
	var buf []byte
	for key, pos := range live {
		value := make([]byte, pos.valueLen)
		if _, err = segs[pos.gen].ReadAt(value, pos.valueOff); err != nil {
			break
		}
		rec := record{key: []byte(key), value: value}
		buf = appendRecord(buf[:0], rec)
		if _, err = bw.Write(buf); err != nil {
			break
		}
		ix.apply(rec, gen, off, int64(len(buf)))
		off += int64(len(buf))
	}
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Close()
		return nil, index{}, 0, err
	}
	return f, ix, off, nil
}

// deleteSegments closes and removes the given segments, oldest first,
// stopping at the first failure so what's left is always a suffix.
func deleteSegments(dir string, segs map[uint64]*os.File) error {
	for _, gen := range slices.Sorted(maps.Keys(segs)) {
		segs[gen].Close()
		if err := os.Remove(segmentPath(dir, gen)); err != nil {
			return err
		}
	}
	return syncDir(dir)
}

// Keys returns every key, unordered (a snapshot).
func (s *Store) Keys() [][]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([][]byte, 0, len(s.ix.m))
	for k := range s.ix.m {
		keys = append(keys, []byte(k))
	}
	return keys
}

func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Stats{Keys: len(s.ix.m), LogBytes: s.total, StaleBytes: s.ix.stale, Segments: len(s.segments)}
}

func (s *Store) Recovery() Recovery { return s.recovery } // set once by Open

// Sync forces everything written so far to stable storage.
func (s *Store) Sync() error {
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.w.f.Sync()
}

// Close closes every segment. There's no destructor in Go: a Store that
// is never closed keeps its file descriptors until the GC finds the
// *os.File values unreachable (os.File has a cleanup that closes them),
// which may be never.
func (s *Store) Close() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closeAll()
}

func (s *Store) closeAll() error {
	var errs []error
	for _, f := range s.segments {
		errs = append(errs, f.Close())
	}
	return errors.Join(errs...) // Go 1.20: nil if all are nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
