package index

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDirectoryChangeRefresh(t *testing.T) {
	if testing.Short() {
		t.Skip("real Windows notifications")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := t.TempDir()
	lib, err := s.AddLibrary(root, "Library")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RescanLibrary(lib); err != nil {
		t.Fatal(err)
	}
	s.WatchLibraries()
	time.Sleep(3 * time.Second)
	if err = os.WriteFile(filepath.Join(root, "new.mp4"), []byte("example"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if _, ok := s.GetMedia(NewID(root, "new.mp4")); ok {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("new media not indexed")
}
