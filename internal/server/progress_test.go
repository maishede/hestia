package server

import (
	"net/http"
	"testing"

	"hestia/internal/index"
)

func TestProgressClearTimes(t *testing.T) {
	srv, root := libraryFixture(t, "a.mp4", "b.mp4")
	a, b := index.NewID(root, "a.mp4"), index.NewID(root, "b.mp4")
	const path = "/api/progress"
	type state struct {
		Position             float64
		UpdatedAt, ClearedAt int64
	}
	get := func(id string) state {
		return decodeLibraryResponse[state](t, localLibraryRequest(srv, "GET", path+"/"+id, ""))
	}
	write := func(method, url, body string) {
		t.Helper()
		if res := localLibraryRequest(srv, method, url, body); res.Code != http.StatusNoContent {
			t.Fatalf("%s %s: %d %s", method, url, res.Code, res.Body)
		}
	}
	play := func(id string) {
		write("POST", path, `{"mediaId":"`+id+`","position":42,"duration":120}`)
	}
	play(a)
	play(b)
	before := get(b)
	write("DELETE", path+"/"+a, "")
	one := get(a)
	if one.Position != 0 || one.UpdatedAt != 0 || one.ClearedAt <= 0 || get(b) != before {
		t.Fatalf("single delete: a=%+v b=%+v", one, get(b))
	}
	play(a)
	if got := get(a); got.Position != 42 || got.UpdatedAt <= one.ClearedAt {
		t.Fatalf("replay: %+v", got)
	}
	write("DELETE", path, "")
	all := get(a)
	stale := localLibraryRequest(srv, "POST", path, `{"mediaId":"`+a+`","position":60,"clearedAt":0}`)
	if stale.Code != http.StatusConflict || get(a) != all {
		t.Fatalf("delayed write after clear: %d %+v", stale.Code, get(a))
	}
	if all.ClearedAt < one.ClearedAt || all.Position != 0 || all.UpdatedAt != 0 || get(b) != all {
		t.Fatalf("global clear: a=%+v b=%+v", all, get(b))
	}
	play(b)
	if got := get(b); got.Position != 42 || got.UpdatedAt <= all.ClearedAt || got.ClearedAt != all.ClearedAt {
		t.Fatalf("replay after clear: %+v", got)
	}
}
