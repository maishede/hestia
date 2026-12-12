package index

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Storage struct {
	Libraries  map[string]int64
	Duplicates [][]string
	Skipped    int
}
type candidate struct {
	id       string
	size     int64
	modified int64
}

func (s *Store) Storage(ctx context.Context, check bool) Storage {
	result := Storage{Libraries: map[string]int64{}}
	sizes := map[int64][]candidate{}
	s.mu.RLock()
	for _, m := range s.media {
		lib := s.libs[m.LibraryID]
		if lib == nil || !lib.Enabled {
			continue
		}
		result.Libraries[lib.Path] += m.Size
		if check && m.Kind == KindVideo && m.Size > 0 {
			sizes[m.Size] = append(sizes[m.Size], candidate{m.ID, m.Size, m.Mtime.UnixNano()})
		}
	}
	s.mu.RUnlock()
	buf := make([]byte, 256<<10)
	seen := map[string]bool{}
	for _, group := range sizes {
		if len(group) < 2 {
			continue
		}
		matches := map[[32]byte][]string{}
		for _, c := range group {
			if ctx.Err() != nil {
				return result
			}
			path, _, err := s.ResolveMedia(c.id)
			if err != nil {
				result.Skipped++
				continue
			}
			key := filepath.Clean(path)
			if filepath.Separator == '\\' {
				key = strings.ToLower(key)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			hash, ok := fileHash(ctx, path, c, buf)
			if !ok {
				result.Skipped++
				continue
			}
			matches[hash] = append(matches[hash], path)
		}
		for _, paths := range matches {
			if len(paths) > 1 {
				result.Duplicates = append(result.Duplicates, paths)
			}
		}
	}
	return result
}

func fileHash(ctx context.Context, path string, c candidate, buf []byte) (sum [32]byte, ok bool) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() != c.size || before.ModTime().UnixNano() != c.modified {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	h := sha256.New()
	for ctx.Err() == nil {
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			after, e := f.Stat()
			if e == nil && os.SameFile(before, after) && after.Size() == c.size && after.ModTime() == before.ModTime() {
				copy(sum[:], h.Sum(nil))
				ok = true
			}
			return
		}
		if err != nil {
			return
		}
	}
	return
}
