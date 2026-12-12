package progress

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Entry 一条播放进度（多设备最后写入者优先合并）。
type Entry struct {
	MediaID   string  `json:"mediaId"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"`
	UpdatedAt int64   `json:"updatedAt"` // 毫秒
	Device    string  `json:"device,omitempty"`
	Name      string  `json:"name,omitempty"`
	Folder    string  `json:"folder,omitempty"`
	Cleared   bool    `json:"cleared,omitempty"`
	ClearedAt int64   `json:"clearedAt,omitempty"` // Keep the clear boundary even after replay.
}

type Store struct {
	mu         sync.Mutex
	path       string
	m          map[string]*Entry
	renamed    map[string]mediaRedirect
	dirty      bool
	saveFailed bool // 仅由 saver 和等待其退出后的 Close 访问
	stop       chan struct{}
	wg         sync.WaitGroup
}

type mediaRedirect struct {
	to      string // empty when the source was removed
	expires time.Time
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		path: filepath.Join(dataDir, "progress.json"),
		m:    map[string]*Entry{},
		stop: make(chan struct{}),
	}
	raw, err := os.ReadFile(s.path)
	if err == nil {
		var m map[string]*Entry
		if json.Unmarshal(raw, &m) == nil && m != nil {
			s.m = m
		}
	}
	s.wg.Add(1)
	go s.saver()
	return s, nil
}

func (s *Store) Close() {
	close(s.stop)
	s.wg.Wait()
	s.flush(true)
}

func (s *Store) saver() {
	defer s.wg.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.flush(false)
		}
	}
}

func (s *Store) flush(final bool) {
	err := s.save()
	switch {
	case err != nil && final:
		log.Printf("退出时保存播放进度失败：%v", err)
	case err != nil && !s.saveFailed:
		log.Printf("保存播放进度失败，将自动重试：%v", err)
	case err == nil && s.saveFailed:
		log.Print("播放进度保存已恢复")
	}
	s.saveFailed = err != nil
}

func (s *Store) save() error {
	return s.saveWith(writeProgressFile)
}

func (s *Store) saveWith(write func(string, []byte) error) error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	raw, err := json.Marshal(s.m)
	// 只清除当前快照的标记，写盘期间的新修改仍需在下一轮保存。
	s.dirty = err != nil
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := write(s.path, raw); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
}

func writeProgressFile(path string, raw []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Store) Set(e Entry) {
	s.SetIfCurrent(e, nil)
}

// SetIfCurrent checks the last observed clear under the same lock as the write.
// Older clients omit the boundary and retain last-writer-wins behaviour.
func (s *Store) SetIfCurrent(e Entry, observed *int64) (int64, bool) {
	if e.MediaID == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e.MediaID = s.redirectID(e.MediaID)
	if e.MediaID == "" {
		// A deleted file can still be buffered. Acknowledge and discard.
		return 0, true
	}
	e.ClearedAt = s.clearTimeLocked(e.MediaID)
	if observed != nil && *observed != e.ClearedAt {
		return e.ClearedAt, false
	}
	e.Cleared = false
	e.UpdatedAt = s.operationTime(e.MediaID, true)
	s.m[e.MediaID] = &e
	s.dirty = true
	return e.ClearedAt, true
}

// operationTime is called with mu held. A replay must win even in the
// same millisecond as a clear. A clear wins ties with earlier playback.
func (s *Store) operationTime(id string, replay bool) int64 {
	at := time.Now().UnixMilli()
	for _, e := range []*Entry{s.m[""], s.m[id]} {
		if e != nil {
			floor := e.UpdatedAt
			if !replay || e.Cleared {
				floor++
			}
			at = max(at, floor)
		}
	}
	return at
}

func (s *Store) Get(mediaID string) (Entry, bool) {
	e, _ := s.ResumeState(mediaID)
	return e, e.MediaID != ""
}

// ResumeState returns the visible progress and the latest applicable clear time.
func (s *Store) ResumeState(mediaID string) (Entry, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mediaID = s.redirectID(mediaID)
	clearedAt := s.clearTimeLocked(mediaID)
	if e := s.m[mediaID]; mediaID != "" && e != nil && !e.Cleared {
		return *e, clearedAt
	}
	return Entry{}, clearedAt
}

func (s *Store) clearTimeLocked(mediaID string) int64 {
	var clearedAt int64
	if global := s.m[""]; global != nil && global.Cleared {
		clearedAt = global.UpdatedAt
	}
	if e := s.m[mediaID]; mediaID != "" && e != nil {
		if e.Cleared {
			return max(clearedAt, e.UpdatedAt)
		}
		return max(clearedAt, e.ClearedAt)
	}
	return clearedAt
}

func (s *Store) Delete(mediaID string) {
	s.mu.Lock()
	mediaID = s.redirectID(mediaID)
	if mediaID != "" {
		s.m[mediaID] = &Entry{MediaID: mediaID, UpdatedAt: s.operationTime(mediaID, false), Cleared: true}
		s.dirty = true
	}
	s.mu.Unlock()
}

// UpdateMediaIDs removes progress for deleted media and transfers progress
// for descendants whose IDs changed when their parent directory was renamed.
func (s *Store) UpdateMediaIDs(removed []string, moved map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.renamed == nil {
		s.renamed = make(map[string]mediaRedirect)
	}
	for id, redirect := range s.renamed {
		if !now.Before(redirect.expires) {
			delete(s.renamed, id)
		}
	}
	expires := now.Add(2 * time.Hour)
	for _, id := range removed {
		s.renamed[id] = mediaRedirect{expires: expires}
		if _, ok := s.m[id]; id != "" && ok {
			delete(s.m, id)
			s.dirty = true
		}
	}
	for oldID, newID := range moved {
		if oldID == "" || newID == "" || oldID == newID {
			continue
		}
		s.renamed[oldID] = mediaRedirect{to: newID, expires: expires}
		entry, ok := s.m[oldID]
		if !ok {
			continue
		}
		if existing := s.m[newID]; existing == nil || existing.UpdatedAt < entry.UpdatedAt ||
			(existing.UpdatedAt == entry.UpdatedAt && entry.Cleared) {
			entry.MediaID = newID
			s.m[newID] = entry
		}
		delete(s.m, oldID)
		s.dirty = true
	}
}

// Follow redirects for media still buffered on another device after a rename.
// Called with mu held.
func (s *Store) redirectID(id string) string {
	now := time.Now()
	for range len(s.renamed) {
		redirect, ok := s.renamed[id]
		if !ok {
			return id
		}
		if !now.Before(redirect.expires) {
			delete(s.renamed, id)
			return id
		}
		id = redirect.to
		if id == "" {
			return ""
		}
	}
	return id
}

func (s *Store) Clear() {
	s.mu.Lock()
	at := time.Now().UnixMilli()
	for _, e := range s.m {
		if e != nil {
			at = max(at, e.UpdatedAt+1)
		}
	}
	s.m = map[string]*Entry{"": {UpdatedAt: at, Cleared: true}}
	s.dirty = true
	s.mu.Unlock()
}

// Recent 返回最近观看（有效断点：看了 30s 以上且未到结尾）。
func (s *Store) Recent(n int) []Entry {
	if n <= 0 || n > 50 {
		n = 12
	}
	s.mu.Lock()
	out := make([]Entry, 0, len(s.m))
	for id, e := range s.m {
		if id != "" && e != nil && !e.Cleared && e.Position > 30 && (e.Duration <= 0 || e.Position < e.Duration*0.97) {
			out = append(out, *e)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	if len(out) > n {
		out = out[:n]
	}
	return out
}
