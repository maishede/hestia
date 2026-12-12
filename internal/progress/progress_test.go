package progress

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClearSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Set(Entry{MediaID: "film", Position: 42})
	s.Clear()
	s.Close()
	s, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, ok := s.Get("film"); ok || len(s.Recent(12)) != 0 {
		t.Fatal("cleared progress still visible")
	}
	if _, ok := s.Get(""); ok {
		t.Fatal("global marker visible")
	}
	if len(s.m) != 1 || s.m[""] == nil || s.m[""].UpdatedAt <= 0 {
		t.Fatal("missing persisted global clear time")
	}
	if e, at := s.ResumeState("film"); e != (Entry{}) || at != s.m[""].UpdatedAt {
		t.Fatalf("after restart: %+v, clearedAt=%d", e, at)
	}
}

func TestDeleteAffectsOneMedia(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Set(Entry{MediaID: "a", Position: 42, Name: "title", Folder: "folder", Device: "device"})
	s.Set(Entry{MediaID: "b", Position: 55})
	s.Delete("a")
	s.Close()
	s, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, ok := s.Get("a"); ok {
		t.Fatal("deleted progress visible")
	}
	if got := s.Recent(12); len(got) != 1 || got[0].MediaID != "b" {
		t.Fatalf("recent: %+v", got)
	}
	marker := s.m["a"]
	if marker == nil || marker.UpdatedAt <= 0 || marker.Name != "" || marker.Folder != "" || marker.Device != "" {
		t.Fatalf("invalid deletion marker: %+v", marker)
	}
	if e, at := s.ResumeState("a"); e != (Entry{}) || at != marker.UpdatedAt {
		t.Fatalf("after restart: %+v, clearedAt=%d", e, at)
	}
}

func TestDelayedSaveCannotOverwriteReplay(t *testing.T) {
	s := &Store{m: make(map[string]*Entry)}
	entry := Entry{MediaID: "a", Position: 60}
	for _, clear := range []func(){s.Clear, func() { s.Delete("a") }, s.Clear} {
		_, old := s.ResumeState("a")
		clear()
		_, current := s.ResumeState("a")
		entry.Position = 35
		if _, ok := s.SetIfCurrent(entry, &current); !ok {
			t.Fatal("new replay rejected")
		}
		entry.Position = 60
		if _, ok := s.SetIfCurrent(entry, &old); ok {
			t.Fatal("late save accepted")
		}
		if got, at := s.ResumeState("a"); got.Position != 35 || at != current {
			t.Fatalf("replay overwritten: %+v %d", got, at)
		}
	}
}

func TestProgressClearOrderingAndRedirects(t *testing.T) {
	// Pin the timestamp floor ahead of the clock without sleeping.
	at := time.Now().Add(time.Minute).UnixMilli()
	s := &Store{m: map[string]*Entry{"": {UpdatedAt: at, Cleared: true}}}
	s.Delete("old")
	_, deletedAt := s.ResumeState("old")
	if deletedAt <= at {
		t.Fatal("single clear must invalidate writes from before the deletion")
	}
	s.UpdateMediaIDs([]string{"removed"}, map[string]string{"old": "new"})
	s.Delete("removed")
	s.Set(Entry{MediaID: "removed", Position: 42})
	if len(s.m) != 2 || s.m["new"] == nil || !s.m["new"].Cleared || s.m[""].UpdatedAt != at {
		t.Fatalf("unexpected markers: %+v", s.m)
	}
	s.Set(Entry{MediaID: "old", Position: 42})
	e, clearedAt := s.ResumeState("new")
	if e.MediaID != "new" || e.UpdatedAt <= deletedAt || clearedAt != deletedAt || e.Cleared {
		t.Fatalf("replay after rename: %+v, clearedAt=%d", e, clearedAt)
	}
}

func TestProgressLegacyJSON(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"a":{"mediaId":"a","position":0,"updatedAt":123},"b":{"mediaId":"b","position":42,"updatedAt":124}}`)
	if err := os.WriteFile(filepath.Join(dir, "progress.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if e, ok := s.Get("a"); !ok || e.Position != 0 || e.UpdatedAt != 123 {
		t.Fatalf("legacy zero: %+v", e)
	}
	if got := s.Recent(12); len(got) != 1 || got[0].Position != 42 {
		t.Fatalf("legacy recent: %+v", got)
	}
}

func TestSaveRetriesAfterWriteFailure(t *testing.T) {
	testSaveRetry(t, ".tmp")
}

func TestSaveRetriesAfterRenameFailure(t *testing.T) {
	testSaveRetry(t, "")
}

func testSaveRetry(t *testing.T, suffix string) {
	t.Helper()
	s := &Store{path: filepath.Join(t.TempDir(), "progress.json"), m: make(map[string]*Entry)}
	blocker := s.path + suffix
	if err := os.Mkdir(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	s.Set(Entry{MediaID: "film", Position: 42, Duration: 120})
	want, _ := s.Get("film")
	if err := s.save(); err == nil {
		t.Fatal("expected save error")
	}
	if _, err := os.ReadFile(s.path); err == nil {
		t.Fatal("unexpected successful save")
	}
	if suffix == "" {
		if _, err := os.Stat(s.path + ".tmp"); err != nil {
			t.Fatalf("expected successful temporary write: %v", err)
		}
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatalf("retry without another Set: %v", err)
	}
	var got map[string]Entry
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["film"] != want {
		t.Fatalf("saved %+v, want %+v", got["film"], want)
	}
}

func TestSavePreservesConcurrentChange(t *testing.T) {
	dir := t.TempDir()
	s := &Store{path: filepath.Join(dir, "progress.json"), m: make(map[string]*Entry)}
	s.Set(Entry{MediaID: "film", Position: 42})
	started := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.saveWith(func(path string, raw []byte) error {
			close(started)
			<-resume
			return writeProgressFile(path, raw)
		})
	}()
	<-started
	s.Set(Entry{MediaID: "film", Position: 84})
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, ok := reopened.Get("film"); !ok || got.Position != 84 {
		t.Fatalf("reopened position = %v, want 84", got.Position)
	}
}
