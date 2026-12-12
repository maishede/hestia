package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hestia/internal/index"
)

type compatibilitySource struct {
	Size     int64 `json:"size"`
	Modified int64 `json:"modified"`
}

func sourceVersion(path string) (compatibilitySource, error) {
	info, err := os.Stat(path)
	if err != nil {
		return compatibilitySource{}, err
	}
	if !info.Mode().IsRegular() {
		return compatibilitySource{}, errors.New("原片不可用")
	}
	return compatibilitySource{Size: info.Size(), Modified: info.ModTime().UnixNano()}, nil
}

type compatibilityItem struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Source         compatibilitySource `json:"source"`
	Added          time.Time           `json:"added"`
	Status         string              `json:"status"`
	Error          string              `json:"error,omitempty"`
	Directory      string              `json:"directory,omitempty"`
	Token          string              `json:"token,omitempty"`
	OutputSize     int64               `json:"outputSize,omitempty"`
	OutputModified int64               `json:"outputModified,omitempty"`
	Adjacent       bool                `json:"adjacent,omitempty"`
	OutputName     string              `json:"outputName,omitempty"`
	Encoder        string              `json:"encoder,omitempty"`
}

type compatibilitySnapshot struct {
	Items     []compatibilityItem `json:"items"`
	Active    bool                `json:"active"`
	Current   string              `json:"current"`
	Total     int                 `json:"total"`
	Completed int                 `json:"completed"`
	Percent   int                 `json:"percent"`
	Verifying bool                `json:"verifying"`
	Error     string              `json:"error,omitempty"`
}

type compatibilityEvidence struct {
	directFailed bool
	playedHLS    bool
	seen         time.Time
}

type compatibilityQueue struct {
	s                         *Server
	path                      string
	mu                        sync.Mutex
	items                     map[string]compatibilityItem
	evidence                  map[string]compatibilityEvidence
	cancel                    context.CancelFunc
	closed                    bool
	verifying                 bool
	done                      chan struct{}
	current                   string
	total, completed, percent int
	runError                  string
}

func newCompatibilityQueue(s *Server) *compatibilityQueue {
	q := &compatibilityQueue{s: s, path: filepath.Join(s.dataDir, "compatibility-queue.json"),
		items: make(map[string]compatibilityItem), evidence: make(map[string]compatibilityEvidence), percent: -1}
	if data, err := os.ReadFile(q.path); err == nil {
		var previous map[string]compatibilityItem
		if err := json.Unmarshal(data, &previous); err != nil {
			q.log("兼容队列读取失败: %v", err)
		} else if previous != nil {
			q.items = previous
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		q.log("兼容队列读取失败: %v", err)
	}
	for id, item := range q.items {
		// Copies made by the previous version may only contain the first audio track.
		if item.Status == "running" || (item.Status == "ready" && !item.Adjacent) {
			item.Status = "pending"
			q.items[id] = item
		}
	}
	return q
}

func (q *compatibilityQueue) log(format string, args ...any) {
	if q.s.logger != nil {
		q.s.logger.Printf(format, args...)
	}
}

func (q *compatibilityQueue) update(item compatibilityItem) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.updateLocked(item)
}

func (q *compatibilityQueue) updateLocked(item compatibilityItem) error {
	old, existed := q.items[item.ID]
	q.items[item.ID] = item
	data, err := json.Marshal(q.items)
	if err == nil {
		err = os.WriteFile(q.path+".tmp", data, 0o600)
	}
	if err == nil {
		err = os.Rename(q.path+".tmp", q.path)
	}
	if err != nil {
		if existed {
			q.items[item.ID] = old
		} else {
			delete(q.items, item.ID)
		}
	}
	return err
}

func (q *compatibilityQueue) observe(id, attempt, event string, code int, detail string) {
	directFailed := event == "direct_error" && detail != "compatible" && code >= 2 && code <= 4
	playedHLS := event == "playing" && detail == "hls"
	if !directFailed && !playedHLS {
		return
	}
	key := id + "/" + attempt
	now := time.Now()
	q.mu.Lock()
	if len(q.evidence) >= 512 {
		var oldest string
		for other, ev := range q.evidence {
			if now.Sub(ev.seen) > 30*time.Minute {
				delete(q.evidence, other)
			} else if oldest == "" || ev.seen.Before(q.evidence[oldest].seen) {
				oldest = other
			}
		}
		if len(q.evidence) >= 512 {
			delete(q.evidence, oldest)
		}
	}
	ev := q.evidence[key]
	if !ev.seen.IsZero() && now.Sub(ev.seen) > 30*time.Minute {
		ev = compatibilityEvidence{}
	}
	ev.directFailed = ev.directFailed || directFailed
	ev.playedHLS = ev.playedHLS || playedHLS
	ev.seen = now
	if ev.directFailed && ev.playedHLS {
		delete(q.evidence, key)
		q.mu.Unlock()
		q.enqueue(id)
		return
	}
	q.evidence[key] = ev
	q.mu.Unlock()
}

func (q *compatibilityQueue) capture(id string) compatibilityItem {
	path, media, err := q.s.store.ResolveMedia(id)
	if err != nil || media.Kind != index.KindVideo {
		return compatibilityItem{}
	}
	version, err := sourceVersion(path)
	if err != nil {
		return compatibilityItem{}
	}
	return compatibilityItem{ID: id, Name: media.Name + media.Ext, Source: version, Added: time.Now(), Status: "pending"}
}

func (q *compatibilityQueue) enqueue(id string) {
	item := q.capture(id)
	if item.ID == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	old, ok := q.items[id]
	if ok && (old.Status == "running" || (old.Source == item.Source && (old.Status != "ready" || validCompatibilityOutput(old)))) {
		return
	}
	if err := q.updateLocked(item); err != nil {
		q.log("兼容队列保存失败 media=%s error=%q", id, err)
	}
}

func (item compatibilityItem) outputPath() string {
	if !item.Adjacent {
		return filepath.Join(item.Directory, item.ID+"-"+item.Token+".mp4")
	}
	// The leading dot keeps generated files out of the existing library scanner.
	name := filepath.Base(item.Name)
	stem := []rune(strings.TrimSuffix(name, filepath.Ext(name)))
	if len(stem) > 72 {
		stem = stem[:72]
	}
	return filepath.Join(item.Directory, ".hestia-compatible-"+item.Token+"-"+string(stem)+".mp4")
}

func validCompatibilityOutput(item compatibilityItem) bool {
	if !playbackMediaPattern.MatchString(item.ID) || !playbackAttemptPattern.MatchString(item.Token) || !filepath.IsAbs(item.Directory) || item.OutputSize <= 0 {
		return false
	}
	info, err := os.Lstat(item.outputPath())
	return err == nil && info.Mode().IsRegular() && info.Size() == item.OutputSize &&
		info.ModTime().UnixNano() == item.OutputModified
}

func (q *compatibilityQueue) readyItem(id, original string) (compatibilityItem, bool) {
	q.mu.Lock()
	item, ok := q.items[id]
	q.mu.Unlock()
	if !ok || item.ID != id || item.Status != "ready" || !validCompatibilityOutput(item) {
		return compatibilityItem{}, false
	}
	stamp, err := sourceVersion(original)
	return item, err == nil && stamp == item.Source
}

func (q *compatibilityQueue) snapshot() compatibilitySnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	status := compatibilitySnapshot{Items: make([]compatibilityItem, 0, len(q.items)), Active: q.cancel != nil,
		Current: q.current, Total: q.total, Completed: q.completed, Percent: q.percent, Verifying: q.verifying, Error: q.runError}
	for _, item := range q.items {
		if item.Status == "ready" {
			item.OutputName = filepath.Base(item.outputPath())
		}
		status.Items = append(status.Items, item)
	}
	sort.Slice(status.Items, func(i, j int) bool { return status.Items[i].Added.Before(status.Items[j].Added) })
	return status
}

func (s *Server) CompatibilitySnapshot() compatibilitySnapshot { return s.compat.snapshot() }

var compatibilityHistoryLine = regexp.MustCompile(`playback attempt=([0-9a-f]{16}) media=([A-Za-z0-9_-]{12}) event=(direct_error|playing) code=([0-9]+) detail="([a-z_-]*)"`)

func (s *Server) ImportCompatibilityHistory() {
	logFile, err := os.Open(filepath.Join(s.dataDir, "logs", "hestia.log"))
	if err != nil {
		return
	}
	defer logFile.Close()
	scanner := bufio.NewScanner(logFile)
	for scanner.Scan() {
		match := compatibilityHistoryLine.FindStringSubmatch(scanner.Text())
		if match != nil {
			code, _ := strconv.Atoi(match[4])
			s.compat.observe(match[2], match[1], match[3], code, match[5])
		}
	}
}

func (s *Server) StartCompatibility() error {
	if !s.tc.FFmpegOK() || !s.tc.FFprobeOK() {
		return errors.New("兼容转换需要 FFmpeg 和 FFprobe")
	}
	q := s.compat
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errors.New("兼容队列正在关闭")
	}
	if q.cancel != nil {
		return errors.New("兼容队列已在运行")
	}
	var jobs []compatibilityItem
	for _, item := range q.items {
		if item.Status == "pending" || item.Status == "failed" {
			jobs = append(jobs, item)
		}
	}
	if len(jobs) == 0 {
		return errors.New("队列里没有等待转换的影片")
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Added.Before(jobs[j].Added) })
	ctx, cancel := context.WithCancel(context.Background())
	q.cancel, q.done = cancel, make(chan struct{})
	q.total, q.completed, q.percent, q.runError = len(jobs), 0, -1, ""
	go q.run(ctx, jobs)
	return nil
}

func (s *Server) StopCompatibility() {
	q := s.compat
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.cancel != nil {
		q.cancel()
	}
}

func (s *Server) CloseCompatibility() {
	q := s.compat
	q.mu.Lock()
	q.closed = true
	if q.cancel != nil {
		q.cancel()
	}
	done := q.done
	q.mu.Unlock()
	if done != nil {
		<-done
	}
}
