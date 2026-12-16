// Package dupfind finds files with identical contents.
//
// The algorithm narrows candidates in stages, from cheap to expensive:
//
//	walk the tree ─► group by size ─► hash the contents (SHA-256) ─► group by hash
//
// Files of a size nobody else has can't be duplicates, so most files are
// never read at all.
package dupfind

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
)

// Options controls a scan. The zero value is ready to use.
type Options struct {
	// MinSize skips files smaller than this many bytes. Empty files are
	// always skipped: they are all "identical", which is never useful.
	MinSize int64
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
	BytesHashed  int64 // bytes read to compute hashes
}

// Find scans every regular file in fsys. Symbolic links are not followed.
//
// fsys is an interface, so the same code scans a real directory
// (os.DirFS("/some/dir")), an in-memory tree in tests (fstest.MapFS), a
// zip file (zip.Reader), or an embedded one (embed.FS).
func Find(fsys fs.FS, opts Options) (*Result, error) {
	minSize := max(opts.MinSize, 1)
	res := &Result{}

	// Stage 1: walk, keeping only path and size.
	bySize := make(map[int64][]string)
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Unreadable directory (or root). Record it and keep walking;
			// returning the error would abort the whole walk.
			res.Errors = append(res.Errors, err)
			return nil
		}
		if !d.Type().IsRegular() { // directories, symlinks, devices, sockets...
			return nil
		}
		info, err := d.Info()
		if err != nil {
			res.Errors = append(res.Errors, err)
			return nil
		}
		res.FilesScanned++
		if info.Size() >= minSize {
			bySize[info.Size()] = append(bySize[info.Size()], path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}

	// Stage 2: hash only files that share their size with another file.
	// maps.Keys returns an iterator (Go 1.23); slices.Sorted collects it.
	// Sorting makes the order of reads, and of Errors, deterministic.
	for _, size := range slices.Sorted(maps.Keys(bySize)) {
		paths := bySize[size]
		if len(paths) < 2 {
			continue
		}
		byHash := make(map[string][]string)
		for _, path := range paths {
			sum, n, err := hashFile(fsys, path)
			res.BytesHashed += n
			if err != nil {
				res.Errors = append(res.Errors, err)
				continue
			}
			byHash[sum] = append(byHash[sum], path)
		}
		for sum, same := range byHash {
			if len(same) >= 2 {
				slices.Sort(same)
				res.Groups = append(res.Groups, Group{Size: size, Hash: sum, Paths: same})
			}
		}
	}

	// Map iteration order is deliberately random in Go, so sort for
	// deterministic output.
	slices.SortFunc(res.Groups, func(a, b Group) int {
		return cmp.Or(
			cmp.Compare(b.Wasted(), a.Wasted()), // largest waste first
			cmp.Compare(a.Paths[0], b.Paths[0]),
		)
	})
	return res, nil
}

// hashFile returns the hex SHA-256 of a file and how many bytes it read.
func hashFile(fsys fs.FS, path string) (string, int64, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return "", 0, err // already "open <path>: <reason>"
	}
	defer f.Close() // runs when hashFile returns, on every path

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
