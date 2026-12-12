package index

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestSearchFolders(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "library")
	offline := filepath.Join(base, "offline")
	for _, file := range []string{"周末电影/第一部.mp4", "系列/周末电影/花絮/photo.jpg", "周末电影空/notes.txt", "合集10/a.mp4", "合集2/b.mp4", "旧合集/c.mp4"} {
		writeScanFile(t, root, file)
	}
	writeScanFile(t, offline, "周末电影/第二部.mp4")
	s, err := New(filepath.Join(base, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, path := range []string{root, offline} {
		id, err := s.AddLibrary(path, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RescanLibrary(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(offline, offline+"-gone"); err != nil {
		t.Fatal(err)
	}
	if err := s.RescanLibrary(s.LibID(offline)); err == nil {
		t.Fatal("expected unavailable library")
	}
	want := []string{NewID(root, "周末电影"), NewID(root, "系列/周末电影")}
	slices.Sort(want)
	for _, q := range []string{"周末电影", "zmdy", "zhoumodianying", "周末 电影"} {
		got := s.SearchFolders(q, 1, 20, "relevance", "desc")
		if got.Total != 2 || len(got.Folders) != 2 || got.Folders[0].ID != want[0] || got.Folders[1].ID != want[1] {
			t.Errorf("%q: %+v", q, got)
		}
		if s.Search(q, 1, 20, "", "").Total != 0 {
			t.Errorf("folder match leaked into media for %q", q)
		}
	}
	for _, q := range []string{" ", "不存在", "周末 花絮"} {
		if got := s.SearchFolders(q, 0, 0, "", ""); got.Total != 0 || got.Folders == nil || got.Page != 1 || got.Size != 20 {
			t.Errorf("empty %q: %+v", q, got)
		}
	}
	for i, name := range []string{"合集10", "旧合集", "合集2"} {
		s.folders[NewID(root, name)].Mtime = time.Unix(int64(i), 0)
	}
	for _, tc := range []struct{ sort, order, first string }{
		{"relevance", "desc", "合集2"}, {"mtime", "asc", "合集10"}, {"mtime", "desc", "合集2"},
	} {
		got := s.SearchFolders("合集", 1, 1, tc.sort, tc.order)
		if got.Total != 3 || len(got.Folders) != 1 || got.Folders[0].Name != tc.first {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}
