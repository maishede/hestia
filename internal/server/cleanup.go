package server

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
)

type CleanupReport struct {
	Count           int
	Bytes           int64
	Token           string
	Files           []string
	Removed, Failed int
}

var generatedNames = map[string]*regexp.Regexp{
	"img":   regexp.MustCompile("^[A-Za-z0-9_-]{12}-[0-9]+-[0-9]+(-[0-9]+)?[.]jpg$"),
	"thumb": regexp.MustCompile("^[A-Za-z0-9_-]{12}-[0-9]+-[0-9]+[.]jpg$"),
	"sub":   regexp.MustCompile("^[A-Za-z0-9_-]{12}-[0-9]+-[0-9]+[.]vtt$"),
}

func safeDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

// A confirmation applies only to the exact previewed set. No caller paths are accepted.
func (s *Server) Cleanup(kind, confirmation string) CleanupReport {
	var r CleanupReport
	files := map[string]os.FileInfo{}
	ids := map[string]string{}
	digest := sha256.New()
	add := func(path string) {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		files[path] = info
		r.Bytes += info.Size()
		r.Count++
		fmt.Fprintf(digest, "%q %d %d\n", path, info.Size(), info.ModTime().UnixNano())
	}
	if kind == "cache" {
		base := filepath.Join(s.dataDir, "cache")
		if !safeDir(base) {
			return r
		}
		for _, folder := range []string{"img", "thumb", "sub"} {
			dir := filepath.Join(base, folder)
			if !safeDir(dir) {
				continue
			}
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if generatedNames[folder].MatchString(entry.Name()) {
					add(filepath.Join(dir, entry.Name()))
				}
			}
		}
	} else if kind == "compat" {
		q := s.compat
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.cancel != nil || q.closed {
			return r
		}
		for _, id := range slices.Sorted(maps.Keys(q.items)) {
			item := q.items[id]
			if item.ID != id || !item.Adjacent || item.Status != "ready" || !validCompatibilityOutput(item) {
				continue
			}
			src, _, err := s.store.ResolveMedia(id)
			if err != nil || filepath.Dir(src) != item.Directory || !safeDir(item.Directory) {
				continue
			}
			version, err := sourceVersion(src)
			if err != nil || version != item.Source {
				continue
			}
			path := item.outputPath()
			if filepath.Clean(src) == path {
				continue
			}
			add(path)
			ids[path] = id
			r.Files = append(r.Files, path)
		}
	}
	r.Token = fmt.Sprintf("%x", digest.Sum(nil))
	if confirmation == "" || confirmation != r.Token {
		return r
	}
	for path, original := range files {
		info, err := os.Lstat(path)
		if err != nil || !os.SameFile(info, original) || info.Size() != original.Size() || info.ModTime() != original.ModTime() || os.Remove(path) != nil {
			r.Failed++
			continue
		}
		r.Removed++
		if id := ids[path]; id != "" {
			item := s.compat.items[id]
			item.Status = "pending"
			item.OutputSize = 0
			item.OutputModified = 0
			if s.compat.updateLocked(item) != nil {
				r.Failed++
			}
		}
	}
	return r
}
