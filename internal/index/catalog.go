package index

import (
	"math/rand/v2"
	"sort"
	"strings"
)

type CatalogQuery struct {
	Mode, Query, Kind, Sort string
	IDs, Exclude            []string
	Page, MinMB             int
	Subtitles               bool
}
type CatalogItem struct {
	MediaSummary
	Added int64  `json:"added"`
	Where string `json:"where"`
}

func (s *Store) Catalog(q CatalogQuery) ([]CatalogItem, int) {
	ranks := map[string]int{}
	for i, id := range q.IDs {
		ranks[id] = i + 1
	}
	for _, id := range q.Exclude {
		ranks[id] = -1
	}
	term := strings.ToLower(strings.TrimSpace(q.Query))
	type match struct {
		ID, Name              string
		Size, Added, Modified int64
	}
	rows := []match{}
	s.mu.RLock()
	for _, m := range s.media {
		l := s.libs[m.LibraryID]
		if l == nil || !l.Enabled || m.CoverOf != "" {
			continue
		}
		if ranks[m.ID] < 0 || q.IDs != nil && ranks[m.ID] == 0 {
			continue
		}
		if q.Mode == "root" && m.FolderID != "" || q.Mode == "random" && m.Kind != KindVideo {
			continue
		}
		if q.Kind != "" && q.Kind != m.Kind.String() || q.Subtitles && len(m.SubIDs) == 0 {
			continue
		}
		if m.Size>>20 < int64(q.MinMB) || term != "" && !strings.Contains(strings.ToLower(m.RelPath), term) {
			continue
		}
		rows = append(rows, match{m.ID, m.Name, m.Size, s.added[m.ID], m.Mtime.UnixNano()})
	}
	s.mu.RUnlock()
	n := len(rows)
	if q.Mode == "random" && n > 0 {
		rows = rows[rand.IntN(n):][:1]
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch q.Sort {
		case "name":
			if a.Name != b.Name {
				return a.Name < b.Name
			}
		case "size":
			if a.Size != b.Size {
				return a.Size > b.Size
			}
		default:
			if q.Mode == "history" {
				return ranks[a.ID] < ranks[b.ID]
			}
			if a.Added != b.Added {
				return a.Added > b.Added
			}
			if a.Modified != b.Modified {
				return a.Modified > b.Modified
			}
		}
		return a.ID < b.ID
	})
	start := min(len(rows), (min(max(q.Page, 1), len(rows)+1)-1)*20)
	if q.Mode == "random" {
		start = 0
	}
	// Only resolve paths and covers for the requested page. A concurrent
	// rescan can remove a match while we sort the immutable keys above.
	result := make([]CatalogItem, 0, 20)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, row := range rows[start:min(start+20, len(rows))] {
		m := s.media[row.ID]
		if m == nil {
			continue
		}
		lib := s.libs[m.LibraryID]
		if lib == nil || !lib.Enabled {
			continue
		}
		where := lib.Label
		if m.FolderID != "" {
			where = s.whereLocked(m.FolderID)
		}
		result = append(result, CatalogItem{mediaSummary(m), row.Added, where})
	}
	return result, n
}
