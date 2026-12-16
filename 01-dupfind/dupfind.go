// Package dupfind finds files with identical contents.
//
// The algorithm narrows candidates in stages, from cheap to expensive:
//
//	walk ─► group by size ─► hash first 4 KiB ─► regroup ─► hash whole file ─► regroup
//
// Files of a size nobody else has can't be duplicates, so most files are
// never read at all; files that differ early are never read in full.
// The hashing stages run on a pool of goroutines.
package dupfind

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"runtime"
	"slices"
)

// PrefixSize is how much of each candidate is hashed in the cheap stage.
const PrefixSize = 4096

// Options controls a scan. The zero value is ready to use.
type Options struct {
	// MinSize skips files smaller than this many bytes. Empty files are
	// always skipped: they are all "identical", which is never useful.
	MinSize int64
	// Workers is the number of goroutines hashing files at the same time.
	// 0 means runtime.GOMAXPROCS(0), the number of CPUs Go will use.
	Workers int
}

// Group is a set of files with identical contents.
type Group struct {
	Size  int64    `json:"size"`   // bytes per file
	Hash  string   `json:"sha256"` // hex SHA-256 of the contents
	Paths []string `json:"paths"`  // sorted, at least 2
}

// Wasted is the space that deleting all but one copy would free.
func (g Group) Wasted() int64 { return g.Size * int64(len(g.Paths)-1) }

// Result is the outcome of a scan.
type Result struct {
	Groups []Group // sorted by Wasted, largest first
	// Errors are per-file problems (permission denied, file vanished...).
	// The scan skips those files and carries on.
	Errors       []error
	FilesScanned int   // regular files seen
	BytesHashed  int64 // bytes read to compute hashes, all stages
}

// file is one candidate moving through the pipeline.
type file struct {
	path string
	size int64
}

// walkItem is what the walker goroutine sends: a file or an error.
type walkItem struct {
	file
	err error
}

// Find scans every regular file in fsys. Symbolic links are not followed.
//
// fsys is an interface, so the same code scans a real directory
// (os.DirFS("/some/dir")), an in-memory tree in tests (fstest.MapFS), a
// zip file (zip.Reader), or an embedded one (embed.FS).
func Find(fsys fs.FS, opts Options) (*Result, error) {
	minSize := max(opts.MinSize, 1)
	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	res := &Result{}

	// Stage 1: one goroutine walks and sends; this goroutine receives and
	// is the only one touching bySize and res. No locks needed: the map
	// has a single owner, and the channel hands it the data.
	items := make(chan walkItem, 64)
	walkErr := make(chan error, 1)
	go func() {
		defer close(items) // the sender closes; that ends the range below
		walkErr <- fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				items <- walkItem{err: err} // unreadable directory: report, keep walking
				return nil
			}
			if !d.Type().IsRegular() { // directories, symlinks, devices, sockets...
				return nil
			}
			info, err := d.Info()
			if err != nil {
				items <- walkItem{err: err}
				return nil
			}
			items <- walkItem{file: file{path, info.Size()}}
			return nil
		})
	}()

	bySize := make(map[int64][]file)
	for it := range items {
		if it.err != nil {
			res.Errors = append(res.Errors, it.err)
			continue
		}
		res.FilesScanned++
		if it.size >= minSize {
			bySize[it.size] = append(bySize[it.size], it.file)
		}
	}
	if err := <-walkErr; err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}

	// Stage 2: hash the first PrefixSize bytes of every size-candidate.
	var candidates [][]file
	for _, size := range slices.Sorted(maps.Keys(bySize)) {
		if len(bySize[size]) >= 2 {
			candidates = append(candidates, bySize[size])
		}
	}
	prefixGroups := res.hashAndRegroup(fsys, workers, candidates, PrefixSize)

	// Stage 3: files longer than the prefix need a full hash. For shorter
	// ones the prefix hash already covered the whole file.
	var needFull [][]file
	for _, g := range prefixGroups {
		if g.files[0].size <= PrefixSize {
			res.Groups = append(res.Groups, g.toGroup())
		} else {
			needFull = append(needFull, g.files)
		}
	}
	for _, g := range res.hashAndRegroup(fsys, workers, needFull, -1) {
		res.Groups = append(res.Groups, g.toGroup())
	}

	slices.SortFunc(res.Groups, func(a, b Group) int {
		return cmp.Or(
			cmp.Compare(b.Wasted(), a.Wasted()), // largest waste first
			cmp.Compare(a.Paths[0], b.Paths[0]),
		)
	})
	return res, nil
}

// hashed is a group of files with the same size and the same hash.
type hashed struct {
	sum   string
	files []file
}

func (h hashed) toGroup() Group {
	g := Group{Size: h.files[0].size, Hash: h.sum}
	for _, f := range h.files {
		g.Paths = append(g.Paths, f.path)
	}
	slices.Sort(g.Paths)
	return g
}

// hashAndRegroup hashes every file of every group in parallel (limit
// bytes each, -1 for all), then splits each group by hash, keeping only
// sub-groups that still have 2 or more files. Runs on the caller's
// goroutine except for the hashing itself, so it may update res.
func (res *Result) hashAndRegroup(fsys fs.FS, workers int, groups [][]file, limit int64) []hashed {
	var all []file
	for _, g := range groups {
		all = append(all, g...)
	}
	sums := mapParallel(all, workers, func(f file) hashResult {
		return hashFile(fsys, f.path, limit)
	})

	var out []hashed
	i := 0
	for _, g := range groups {
		byHash := make(map[string][]file)
		for _, f := range g {
			r := sums[i]
			i++
			res.BytesHashed += r.n
			if r.err != nil {
				res.Errors = append(res.Errors, r.err)
				continue
			}
			byHash[r.sum] = append(byHash[r.sum], f)
		}
		for _, sum := range slices.Sorted(maps.Keys(byHash)) {
			if len(byHash[sum]) >= 2 {
				out = append(out, hashed{sum, byHash[sum]})
			}
		}
	}
	return out
}

type hashResult struct {
	sum string
	n   int64 // bytes read
	err error
}

// hashFile returns the hex SHA-256 of the first limit bytes of a file
// (all of it if limit < 0).
func hashFile(fsys fs.FS, path string, limit int64) hashResult {
	f, err := fsys.Open(path)
	if err != nil {
		return hashResult{err: err} // already "open <path>: <reason>"
	}
	defer f.Close() // runs when hashFile returns, on every path

	var r io.Reader = f
	if limit >= 0 {
		r = io.LimitReader(f, limit)
	}
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return hashResult{n: n, err: fmt.Errorf("read %s: %w", path, err)}
	}
	return hashResult{sum: hex.EncodeToString(h.Sum(nil)), n: n}
}
