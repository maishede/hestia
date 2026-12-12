package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"hestia/internal/index"
)

func TestSearchCollectionsResponse(t *testing.T) {
	files := []string{"周末电影/第一部.mp4"}
	for i := 1; i <= 21; i++ {
		files = append(files, fmt.Sprintf("Series%d/Alice-Series%d.mp4", i, i))
	}
	srv, _ := libraryFixture(t, files...)
	type response struct {
		index.SearchResult
		Collections *index.FolderPage
	}
	search := func(query string) response {
		t.Helper()
		res := localLibraryRequest(srv, "GET", "/api/search?"+query, "")
		if strings.Contains(res.Body.String(), "RelPath") || strings.Contains(res.Body.String(), "LibraryID") {
			t.Fatalf("internal folder fields in response: %s", res.Body)
		}
		return decodeLibraryResponse[response](t, res)
	}
	for _, q := range []string{"周末电影", "zmdy"} {
		got := search("q=" + url.QueryEscape(q))
		if got.Total != 0 || len(got.Items) != 0 || len(got.Actors) != 0 || got.Collections == nil || got.Collections.Total != 1 {
			t.Errorf("folder-only %q: %+v", q, got)
		}
	}
	for _, tc := range []struct{ page, folderPage, media, folders int }{{1, 2, 20, 1}, {2, 1, 1, 20}, {1, 3, 20, 0}} {
		got := search(fmt.Sprintf("q=Series&page=%d&folderPage=%d", tc.page, tc.folderPage))
		c := got.Collections
		if got.Total != 21 || got.Page != tc.page || len(got.Items) != tc.media || len(got.Actors) != 1 || got.Actors[0].Count != 21 ||
			c == nil || c.Page != tc.folderPage || c.Total != 21 || c.Size != 20 || c.Folders == nil || len(c.Folders) != tc.folders {
			t.Errorf("pagination %+v: media=%+v collections=%+v", tc, got.SearchResult, c)
		}
	}
	got := search("q=Series&actor=Alice&size=5")
	if got.Total != 21 || len(got.Items) != 5 || (got.Collections != nil && got.Collections.Total != 0) {
		t.Errorf("actor filter: %+v", got)
	}
}
