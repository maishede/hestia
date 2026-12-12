package index

import (
	"fmt"
	"testing"
)

func BenchmarkSearchFirstPage(b *testing.B) {
	for _, n := range []int{10000, 50000} {
		s := &Store{media: make(map[string]*Media, n)}
		for i := 1; i <= n; i++ {
			name := fmt.Sprintf("演员%d-周末电影 Episode %05d", i%200, i)
			id := NewID("library", name)
			full, init := PinyinKeys(name)
			s.media[id] = &Media{ID: id, Kind: KindVideo, Name: name, PyFull: full, PyInit: init}
		}
		for _, q := range []string{"电影", "zmdy", "0499"} {
			b.Run(fmt.Sprintf("%d/%s", n, q), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					s.Search(q, 1, 20, "relevance", "desc")
				}
			})
		}
	}
}
