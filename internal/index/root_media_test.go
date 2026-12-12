package index

import (
	"maps"
	"path/filepath"
	"testing"
)

func rootMediaFixture(t *testing.T) (*Store, string, string) {
	t.Helper()
	base := t.TempDir()
	s, err := New(filepath.Join(base, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	a, b := filepath.Join(base, "A"), filepath.Join(base, "B")
	for _, name := range []string{"Film1.mp4", "Film3.mp4", "photo.jpg", "子目录/Film4.mp4"} {
		writeScanFile(t, a, name)
	}
	for _, name := range []string{"Film2.mp4", "Film3.mp4", "photo.jpg"} {
		writeScanFile(t, b, name)
	}
	for root, label := range map[string]string{a: "甲库", b: ""} {
		id, err := s.AddLibrary(root, label)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RescanLibrary(id); err != nil {
			t.Fatal(err)
		}
	}
	return s, a, b
}

func TestRootMediaStayInLibrary(t *testing.T) {
	s, a, b := rootMediaFixture(t)
	a1, a3 := NewID(a, "Film1.mp4"), NewID(a, "Film3.mp4")
	b2, b3 := NewID(b, "Film2.mp4"), NewID(b, "Film3.mp4")
	if a3 == b3 {
		t.Fatal("same filename in different libraries shares an ID")
	}
	for _, tc := range []struct{ id, prev, next string }{
		{a1, "", a3}, {a3, a1, ""}, {b2, "", b3}, {b3, b2, ""},
		{NewID(a, "photo.jpg"), "", ""}, {NewID(b, "photo.jpg"), "", ""},
	} {
		if _, ok := s.GetMedia(tc.id); !ok {
			t.Fatalf("missing media %s", tc.id)
		}
		prev, next := s.Siblings(tc.id)
		if (prev == nil) != (tc.prev == "") || (prev != nil && prev.ID != tc.prev) ||
			(next == nil) != (tc.next == "") || (next != nil && next.ID != tc.next) {
			t.Errorf("%s: prev=%+v next=%+v, want %q and %q", tc.id, prev, next, tc.prev, tc.next)
		}
	}
}

func TestRootSearchUsesLibraryLabel(t *testing.T) {
	s, a, b := rootMediaFixture(t)
	for _, label := range []string{"甲库", "新名称"} {
		s.SetLibraryLabel(s.LibID(a), label)
		want := map[string]string{
			NewID(a, "Film1.mp4"):     label,
			NewID(a, "Film3.mp4"):     label,
			NewID(a, "子目录/Film4.mp4"): label + " / 子目录",
			NewID(b, "Film2.mp4"):     "B",
			NewID(b, "Film3.mp4"):     "B",
		}
		got := make(map[string]string)
		for _, item := range s.Search("Film", 1, 20, "", "").Items {
			got[item.ID] = item.Where
		}
		if !maps.Equal(got, want) {
			t.Errorf("locations = %v, want %v", got, want)
		}
	}
}
