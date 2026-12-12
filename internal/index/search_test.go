package index

import (
	"cmp"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// fullSortSearch deliberately collects every match and uses the original
// ordering rules independently of the first-page selection implementation.
func fullSortSearch(s *Store, q, actor string, page, size int, sortKey, order string) SearchResult {
	page, size = normalizePage(page, size)
	result := SearchResult{Page: page, Size: size, Items: []SearchItem{}, Actors: []ActorSummary{}}
	tokens := tokenize(q)
	if len(tokens) == 0 {
		return result
	}
	counts := map[string]int{}
	var hits []scoredHit
	for _, m := range s.media {
		if m.Kind == KindImage && m.CoverOf != "" {
			continue
		}
		matched, score := matchItem(strings.ToLower(m.Name), m.PyFull, m.PyInit, tokens)
		if !matched {
			continue
		}
		var name string
		if m.Kind == KindVideo {
			name = actorFromName(m.Name)
			if name != "" {
				counts[name]++
			}
		}
		if actor != "" && actor != name {
			continue
		}
		where := s.libs[m.LibraryID].Label
		if m.FolderID != "" {
			where = s.whereLocked(m.FolderID)
		}
		hits = append(hits, scoredHit{score: score, item: SearchItem{
			ID: m.ID, Kind: m.Kind.String(), Name: m.Name, Size: m.Size, Duration: m.Duration,
			Mtime: m.Mtime.Unix(), Where: where, CardCover: mediaSummary(m).CardCover,
		}})
	}
	for name, count := range counts {
		result.Actors = append(result.Actors, ActorSummary{Name: name, Count: count})
	}
	sortActors(result.Actors)
	slices.SortFunc(hits, func(a, b scoredHit) int {
		comparison, direction := cmp.Compare(a.score, b.score), "desc"
		if sortKey == "mtime" {
			comparison, direction = cmp.Compare(a.item.Mtime, b.item.Mtime), order
		}
		return compareSort(comparison, direction, a.item.Name, b.item.Name, a.item.ID, b.item.ID)
	})
	result.Total = len(hits)
	start, end := pageBounds(result.Total, page, size)
	for _, hit := range hits[start:end] {
		result.Items = append(result.Items, hit.item)
	}
	return result
}

func TestSearchKeepBestHit(t *testing.T) {
	compare := func(a, b scoredHit) int { return cmp.Compare(b.score, a.score) }
	for _, limit := range []int{1, 3, 20} {
		var hits, all []scoredHit
		for _, score := range rand.New(rand.NewSource(42)).Perm(60) {
			hit := scoredHit{score: score}
			hits = keepBestHit(hits, hit, limit, compare)
			all = append(all, hit)
			slices.SortFunc(all, compare)
			if !slices.Equal(hits, all[:min(limit, len(all))]) {
				t.Fatalf("limit=%d after %d candidates: got %v, want %v", limit, len(all), hits, all[:min(limit, len(all))])
			}
		}
	}
}

func TestSearchFirstPageEquivalent(t *testing.T) {
	s := &Store{
		libs:    map[string]*LibraryState{"lib": {Label: "片库"}},
		folders: map[string]*Folder{"dir": {LibraryID: "lib", Name: "合集"}},
		media:   make(map[string]*Media),
	}
	for _, i := range rand.New(rand.NewSource(42)).Perm(144) {
		id := fmt.Sprintf("id%03d", i)
		name := fmt.Sprintf("演员%d-周末电影 Episode %d", i%3, i%18)
		if i%5 == 0 {
			name = "电影 " + name
		}
		m := &Media{ID: id, LibraryID: "lib", Name: name, Size: int64(i), Mtime: time.Unix(int64(i%3), int64(i))}
		m.PyFull, m.PyInit = PinyinKeys(name)
		if i%2 == 0 {
			m.FolderID = "dir"
		}
		if i%7 == 0 {
			m.Kind = KindImage
			if i%14 == 0 {
				m.CoverOf = "poster"
			}
		} else {
			m.Kind, m.Duration = KindVideo, float64(i)+0.5
		}
		s.media[id] = m
	}
	for _, query := range []struct{ q, actor string }{
		{"电影", ""}, {"zmdy", ""}, {"zhoumodianying", "演员1"}, {"电影 17", ""},
		{"Episode", "演员2"}, {"电影", "不存在"}, {"  ", ""}, {"无匹配", ""},
	} {
		for _, sort := range [][2]string{{"relevance", "desc"}, {"mtime", "asc"}, {"mtime", "desc"}} {
			for _, p := range [][2]int{{1, 1}, {1, 20}, {1, 21}, {1, 100}, {2, 20}, {999, 20}, {0, 0}} {
				want := fullSortSearch(s, query.q, query.actor, p[0], p[1], sort[0], sort[1])
				got := s.SearchByActor(query.q, query.actor, p[0], p[1], sort[0], sort[1])
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("query=%+v sort=%v page=%v: got %+v, want %+v", query, sort, p, got, want)
				}
			}
		}
	}
}
