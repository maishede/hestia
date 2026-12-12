package index

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCatalogRootListsAndStorage(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "shows"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("film.mp4", "abc")
	write("shows/same.mkv", "abc")
	write("shows/other.mp4", "xyz")
	open := func() (*Store, string) {
		s, err := New(data)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.AddLibrary(root, "Library")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RescanLibrary(id); err != nil {
			t.Fatal(err)
		}
		return s, id
	}
	s, _ := open()
	rows, n := s.Catalog(CatalogQuery{Mode: "root"})
	if n != 1 || rows[0].Name != "film" || rows[0].Where != "Library" {
		t.Fatal(rows)
	}
	if _, n := s.Catalog(CatalogQuery{IDs: []string{}}); n != 0 {
		t.Fatal("empty favorites leaked catalog")
	}
	if _, n := s.Catalog(CatalogQuery{Query: "SHOWS", Exclude: []string{NewID(root, "shows/same.mkv")}}); n != 1 {
		t.Fatal(n)
	}
	report := s.Storage(t.Context(), true)
	if report.Libraries[root] != 9 || len(report.Duplicates) != 1 || len(report.Duplicates[0]) != 2 {
		t.Fatal(report)
	}
	s.Close()
	time.Sleep(5 * time.Millisecond)
	write("late.mp4", "d")
	old := time.Unix(1212345678, 0)
	if err := os.Chtimes(filepath.Join(root, "late.mp4"), old, old); err != nil {
		t.Fatal(err)
	}
	s, _ = open()
	defer s.Close()
	latest, _ := s.Catalog(CatalogQuery{})
	if latest[0].Name != "late" || latest[1].Added != rows[0].Added {
		t.Fatal(latest)
	}
}
