package server

import (
	"hestia/internal/index"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanupRequiresUnchangedPreview(t *testing.T) {
	srv, root := libraryFixture(t, "Series/film.mp4")
	id := index.NewID(root, "Series/film.mp4")
	dir := filepath.Join(srv.dataDir, "cache", "thumb")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(dir, id+"-32-123.jpg")
	keep := filepath.Join(dir, "notes.jpg")
	write(keep, "unrelated")
	write(cache, "cache")
	first := srv.Cleanup("cache", "")
	if first.Count != 1 || first.Removed != 0 {
		t.Fatal(first)
	}
	write(cache, "replacement")
	if result := srv.Cleanup("cache", first.Token); result.Removed != 0 {
		t.Fatal(result)
	}
	if result := srv.Cleanup("cache", srv.Cleanup("cache", "").Token); result.Removed != 1 {
		t.Fatal(result)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
	item := srv.compat.capture(id)
	item.Directory = filepath.Join(root, "Series")
	item.Token = "4186d8d9e129abc4"
	item.Adjacent = true
	write(item.outputPath(), "converted")
	info, err := os.Stat(item.outputPath())
	if err != nil {
		t.Fatal(err)
	}
	item.Status = "ready"
	item.OutputSize = info.Size()
	item.OutputModified = info.ModTime().UnixNano()
	if err := srv.compat.update(item); err != nil {
		t.Fatal(err)
	}
	plan := srv.Cleanup("compat", "")
	if plan.Count != 1 || plan.Removed != 0 {
		t.Fatal(plan)
	}
	if result := srv.Cleanup("compat", plan.Token); result.Removed != 1 {
		t.Fatal(result)
	}
	if _, err := os.Stat(filepath.Join(root, "Series", "film.mp4")); err != nil {
		t.Fatal(err)
	}
}
func TestSubtitleAdvanceIndependentOfSegmentOffset(t *testing.T) {
	for _, tc := range []struct {
		query   string
		want    int64
		invalid bool
	}{{"advance=-2", -2000, false}, {"offset=45&advance=1.5", 46500, false}, {"advance=31", 0, true}, {"advance=NaN", 0, true}} {
		got, err := subtitleOffset(httptest.NewRequest("GET", "/?"+tc.query, nil))
		if (err != nil) != tc.invalid || got != tc.want {
			t.Fatalf("%s: %d %v", tc.query, got, err)
		}
	}
}
func TestPlaybackOptionsBounds(t *testing.T) {
	if (playbackOptions{Audio: -1}).valid() || (playbackOptions{Height: 9000}).valid() || !(playbackOptions{Audio: 1, Height: 480}).valid() {
		t.Fatal("playback options")
	}
}
