package index

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NaturalLess 数值感知自然排序（"铁2" < "铁10"），忽略大小写；中文按码点序。
func NaturalLess(a, b string) bool {
	return naturalCompare(a, b) < 0
}

func naturalCompare(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		if isDigit(a[0]) && isDigit(b[0]) {
			ia, ib := digitCount(a), digitCount(b)
			na := strings.TrimLeft(a[:ia], "0")
			nb := strings.TrimLeft(b[:ib], "0")
			if len(na) != len(nb) {
				return cmp.Compare(len(na), len(nb))
			}
			if na != nb {
				return cmp.Compare(na, nb)
			}
			a, b = a[ia:], b[ib:]
			continue
		}
		ca, wa := utf8.DecodeRuneInString(a)
		cb, wb := utf8.DecodeRuneInString(b)
		if comparison := cmp.Compare(unicode.ToLower(ca), unicode.ToLower(cb)); comparison != 0 {
			return comparison
		}
		a, b = a[wa:], b[wb:]
	}
	return cmp.Compare(len(a), len(b))
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func digitCount(s string) int {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}

type SearchItem struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"` // video | image
	Name      string  `json:"name"`
	Where     string  `json:"where"` // 所属文件夹面包屑（仅名称，不含物理路径）
	Size      int64   `json:"size,omitempty"`
	Duration  float64 `json:"duration,omitempty"`
	Mtime     int64   `json:"mtime,omitempty"`
	CardCover string  `json:"cardCover,omitempty"`
}

type SearchResult struct {
	Items  []SearchItem   `json:"items"`
	Total  int            `json:"total"`
	Page   int            `json:"page"`
	Size   int            `json:"size"`
	Actors []ActorSummary `json:"actors"`
}

type scoredHit struct {
	item  SearchItem
	score int
}

func compareHit(a, b scoredHit, sortKey, order string) int {
	comparison, direction := cmp.Compare(a.score, b.score), "desc"
	if sortKey == "mtime" {
		comparison, direction = cmp.Compare(a.item.Mtime, b.item.Mtime), order
	}
	return compareSort(comparison, direction, a.item.Name, b.item.Name, a.item.ID, b.item.ID)
}

// keepBestHit 保持前 limit 项有序。满额后，多数候选只需和末项比较一次。
func keepBestHit(hits []scoredHit, hit scoredHit, limit int, compare func(scoredHit, scoredHit) int) []scoredHit {
	if len(hits) == limit && compare(hit, hits[limit-1]) >= 0 {
		return hits
	}
	i, _ := slices.BinarySearchFunc(hits, hit, compare)
	if len(hits) < limit {
		hits = append(hits, scoredHit{})
	}
	copy(hits[i+1:], hits[i:])
	hits[i] = hit
	return hits
}

// Search 按媒体文件名模糊搜索，支持空格分词、子串、拼音和 ASCII 子序列匹配。
func (s *Store) Search(q string, page, size int, sortKey, order string) SearchResult {
	return s.SearchByActor(q, "", page, size, sortKey, order)
}

// SearchByActor filters items by exact actor name while counting actors across all keyword matches.
func (s *Store) SearchByActor(q, actor string, page, size int, sortKey, order string) SearchResult {
	tokens := tokenize(q)
	page, size = normalizePage(page, size)
	res := SearchResult{Items: []SearchItem{}, Page: page, Size: size, Actors: []ActorSummary{}}
	if len(tokens) == 0 {
		return res
	}

	compare := func(a, b scoredHit) int { return compareHit(a, b, sortKey, order) }
	firstPage := page == 1 && size <= 20
	var hits []scoredHit
	if firstPage {
		hits = make([]scoredHit, 0, size)
	}
	actorCounts := make(map[string]int)
	s.mu.RLock()
	for _, m := range s.media {
		if m.Kind == KindImage && m.CoverOf != "" {
			continue // 已并入视频卡片做海报的图片不参与搜索
		}
		matched, score := matchItem(strings.ToLower(m.Name), m.PyFull, m.PyInit, tokens)
		if !matched {
			continue
		}
		var name string
		if m.Kind == KindVideo {
			name = actorFromName(m.Name)
			if name != "" {
				actorCounts[name]++
			}
		}
		if actor != "" && name != actor {
			continue
		}
		item := SearchItem{ID: m.ID, Kind: m.Kind.String(), Name: m.Name, Size: m.Size, Mtime: m.Mtime.Unix(), Duration: m.Duration}
		res.Total++
		hit := scoredHit{item, score}
		if firstPage {
			hits = keepBestHit(hits, hit, size, compare)
		} else {
			hits = append(hits, hit)
		}
	}
	s.mu.RUnlock()

	res.Actors = make([]ActorSummary, 0, len(actorCounts))
	for name, count := range actorCounts {
		res.Actors = append(res.Actors, ActorSummary{Name: name, Count: count})
	}
	sortActors(res.Actors)

	if !firstPage {
		slices.SortFunc(hits, compare)
	}

	start, end := pageBounds(len(hits), page, size)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, h := range hits[start:end] {
		if m := s.media[h.item.ID]; m != nil {
			if m.FolderID != "" {
				h.item.Where = s.whereLocked(m.FolderID)
			} else if lib := s.libs[m.LibraryID]; lib != nil {
				h.item.Where = lib.Label
			}
			h.item.CardCover = mediaSummary(m).CardCover
		}
		res.Items = append(res.Items, h.item)
	}
	return res
}

// SearchFolders 只匹配目录自身的名称，合集和媒体分别计数、分页。
func (s *Store) SearchFolders(q string, page, size int, sortKey, order string) FolderPage {
	page, size = normalizePage(page, size)
	result := FolderPage{Folders: []FolderSummary{}, Page: page, Size: size}
	tokens := tokenize(q)
	if len(tokens) == 0 {
		return result
	}

	type folderHit struct {
		folder *Folder
		score  int
	}
	var hits []folderHit
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, f := range s.folders {
		lib := s.libs[f.LibraryID]
		if f.treeEmpty() || lib == nil || !lib.Enabled || lib.LastErr != "" {
			continue
		}
		if ok, score := matchItem(strings.ToLower(f.Name), f.PyFull, f.PyInit, tokens); ok {
			hits = append(hits, folderHit{f, score})
		}
	}
	slices.SortFunc(hits, func(a, b folderHit) int {
		left, right := a.folder, b.folder
		comparison, direction := cmp.Compare(a.score, b.score), "desc"
		if sortKey == "mtime" {
			comparison, direction = left.Mtime.Compare(right.Mtime), order
		}
		return compareSort(comparison, direction, left.Name, right.Name, left.ID, right.ID)
	})
	result.Total = len(hits)
	start, end := pageBounds(result.Total, page, size)
	for _, hit := range hits[start:end] {
		result.Folders = append(result.Folders, s.folderSummary(hit.folder))
	}
	return result
}

func (s *Store) whereLocked(folderID string) string {
	var parts []string
	cur, ok := s.folders[folderID]
	for ok {
		parts = append(parts, cur.Name)
		if cur.ParentID == "" {
			if lib, ok := s.libs[cur.LibraryID]; ok {
				parts = append(parts, lib.Label)
			}
			break
		}
		cur, ok = s.folders[cur.ParentID]
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " / ")
}

func tokenize(q string) []string {
	fields := strings.Fields(q)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// matchItem 对 名称/全拼/首字母 三个键做 AND 匹配（任一键命中即可）。
func matchItem(lowerName, pyFull, pyInit string, tokens []string) (bool, int) {
	total := 0
	for _, t := range tokens {
		if idx := strings.Index(lowerName, t); idx >= 0 {
			total += 100 - min(idx, 50)
			continue
		}
		if pyFull != "" && strings.Contains(pyFull, t) {
			total += 80
			continue
		}
		if pyInit != "" && strings.Contains(pyInit, t) {
			total += 60
			continue
		}
		if isASCII(t) && isSubsequence(lowerName, t) {
			total += 40
			continue
		}
		return false, 0
	}
	return true, total
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isSubsequence(hay, needle string) bool {
	i := 0
	for j := 0; j < len(hay) && i < len(needle); j++ {
		if hay[j] == needle[i] {
			i++
		}
	}
	return i == len(needle)
}
