package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TranscodeSession 一次 ffmpeg 按需转码会话（HLS VOD，写入临时目录）。
type TranscodeSession struct {
	ID          string    `json:"id"`
	MediaID     string    `json:"mediaId"`
	Dir         string    `json:"-"`
	Start       float64   `json:"start"`
	CreatedAt   time.Time `json:"createdAt"`
	Encoder     string    `json:"encoder"`
	CPUFallback bool      `json:"cpuFallback"`

	options        playbackOptions
	sourcePath     string
	cancel         context.CancelFunc
	done           chan struct{}
	lastAccess     time.Time
	unclaimedUntil time.Time
	trace          playbackTrace
	segmentRead    bool
	hardwareFailed bool
	remux          bool
}

type transcodeReservation struct {
	mediaID   string
	expiresAt time.Time
}

const (
	reservationLifetime       = 2 * time.Minute
	maxReservations           = 1024
	transcodeIdleTimeout      = 2 * time.Minute
	remuxIdleTimeout          = 30 * time.Minute
	transcodeUnclaimedTimeout = 20 * time.Second
	transcodeCleanupInterval  = 5 * time.Second
	hlsSegmentSeconds         = 4
)

var errReservationGone = errors.New("转码会话已取消或已过期")
var errTranscodeStopped = errors.New("转码会话已停止")
var errGPUTranscodeFailed = errors.New("GPU 转码中断")

type Transcoder struct {
	mu           sync.Mutex
	sessions     map[string]*TranscodeSession
	stopping     map[string]*TranscodeSession
	reservations map[string]transcodeReservation
	ffmpeg       string
	gpu          gpuProbe
	logger       *log.Logger
	dataDir      string
	resolve      func(mediaID string) (string, error)
	maxSessions  int

	stop    chan struct{}
	stopped sync.WaitGroup
}

func NewTranscoder(ffmpeg, dataDir string, resolve func(string) (string, error)) *Transcoder {
	t := &Transcoder{
		sessions:     map[string]*TranscodeSession{},
		stopping:     map[string]*TranscodeSession{},
		reservations: map[string]transcodeReservation{},
		ffmpeg:       ffmpeg,
		gpu:          gpuProbe{ffmpeg: ffmpeg},
		dataDir:      dataDir,
		resolve:      resolve,
		maxSessions:  3,
		stop:         make(chan struct{}),
	}
	_ = os.MkdirAll(filepath.Join(dataDir, "transcode"), 0o755)
	// 清掉上次异常退出遗留的孤儿目录
	if ents, err := os.ReadDir(filepath.Join(dataDir, "transcode")); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				_ = os.RemoveAll(filepath.Join(dataDir, "transcode", e.Name()))
			}
		}
	}
	t.stopped.Add(1)
	go t.janitor()
	return t
}

func (t *Transcoder) GPUStatus() GPUStatus                    { return t.gpu.snapshot() }
func (t *Transcoder) DetectGPU(ctx context.Context) GPUStatus { return t.gpu.detect(ctx, true) }

func (t *Transcoder) Close() {
	close(t.stop)
	t.stopped.Wait()
	t.StopAll()
}

func (t *Transcoder) janitor() {
	defer t.stopped.Done()
	tk := time.NewTicker(transcodeCleanupInterval)
	defer tk.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tk.C:
			t.reap(time.Now())
		}
	}
}

func (t *Transcoder) reap(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireReservationsLocked(now)
	for _, s := range t.sessions {
		unclaimedExpired := !s.unclaimedUntil.IsZero() && !now.Before(s.unclaimedUntil)
		idleLimit := transcodeIdleTimeout
		if s.remux {
			idleLimit = remuxIdleTimeout
		}
		if unclaimedExpired || now.Sub(s.lastAccess) >= idleLimit {
			t.killLocked(s, true)
		}
	}
}

func randSID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (t *Transcoder) expireReservationsLocked(now time.Time) {
	for id, reservation := range t.reservations {
		if !now.Before(reservation.expiresAt) {
			delete(t.reservations, id)
		}
	}
}

// Reserve 仅分配可取消的 ID，不启动进程，也不占用转码并发槽位。
func (t *Transcoder) Reserve(mediaID string) (string, error) {
	if t.ffmpeg == "" {
		return "", errors.New("未找到 ffmpeg，无法转码（可将 ffmpeg 放到程序同目录或加入 PATH）")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.expireReservationsLocked(now)
	if len(t.reservations) >= maxReservations {
		return "", errors.New("待启动的转码会话过多")
	}
	sid := t.newSIDLocked()
	t.reservations[sid] = transcodeReservation{mediaID: mediaID, expiresAt: now.Add(reservationLifetime)}
	return sid, nil
}

func (t *Transcoder) newSIDLocked() string {
	for {
		id := randSID()
		if _, exists := t.sessions[id]; exists {
			continue
		}
		if _, exists := t.stopping[id]; exists {
			continue
		}
		if _, exists := t.reservations[id]; !exists {
			return id
		}
	}
}

// Start 为媒体创建会话：加锁段只做会话登记/驱逐，等待首分片在锁外进行，
// 避免一个起播阻塞其他用户长达 30 秒。
// reservationID 为空时兼容旧客户端；非空时只能启动未取消、未过期的预留会话。
func (t *Transcoder) Start(ctx context.Context, mediaID string, startSec float64, reservationID string) (*TranscodeSession, error) {
	return t.startWithEncoder(ctx, mediaID, startSec, reservationID, playbackTrace{}, "")
}

func (t *Transcoder) startWithEncoder(ctx context.Context, mediaID string, startSec float64, reservationID string, trace playbackTrace, encoder string, opts ...playbackOptions) (*TranscodeSession, error) {
	return t.startSession(ctx, mediaID, startSec, reservationID, trace, false, func(ctx context.Context, s *TranscodeSession, ready chan<- error) {
		if len(opts) > 0 {
			s.options = opts[0]
		}
		t.runSession(ctx, s, encoder, ready)
	})
}

func (t *Transcoder) startSession(ctx context.Context, mediaID string, startSec float64, reservationID string, trace playbackTrace, remux bool, run func(context.Context, *TranscodeSession, chan<- error)) (*TranscodeSession, error) {
	if t.ffmpeg == "" {
		trace.logf("event=ffmpeg_unavailable")
		return nil, errors.New("未找到 ffmpeg，无法转码（可将 ffmpeg 放到程序同目录或加入 PATH）")
	}
	if startSec < 0 {
		startSec = 0
	}

	// ---- 加锁段：驱逐最旧会话、创建进程、登记 ----
	t.mu.Lock()
	if err := ctx.Err(); err != nil {
		t.mu.Unlock()
		return nil, err
	}
	sid := reservationID
	if sid != "" {
		reservation, ok := t.reservations[sid]
		if !ok || reservation.mediaID != mediaID || !time.Now().Before(reservation.expiresAt) {
			if ok && !time.Now().Before(reservation.expiresAt) {
				delete(t.reservations, sid)
			}
			t.mu.Unlock()
			return nil, errReservationGone
		}
		delete(t.reservations, sid)
	} else {
		sid = t.newSIDLocked()
	}
	if len(t.sessions) >= t.maxSessions {
		var oldest *TranscodeSession
		for _, s := range t.sessions {
			if oldest == nil || s.lastAccess.Before(oldest.lastAccess) {
				oldest = s
			}
		}
		if oldest != nil {
			t.killLocked(oldest, true)
		}
	}
	abs, err := t.resolve(mediaID)
	if err != nil {
		t.mu.Unlock()
		trace.logf("event=transcode_source_unavailable")
		return nil, err
	}
	dir := filepath.Join(t.dataDir, "transcode", sid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.mu.Unlock()
		trace.logf("event=transcode_directory_unavailable error_type=%T", err)
		return nil, err
	}
	// The process belongs to the session after the HTTP response has completed.
	runCtx, cancel := context.WithCancel(context.Background())
	if trace.logger == nil && t.logger != nil {
		trace = playbackTrace{logger: t.logger, attempt: "-", mediaID: mediaID}
	}
	s := &TranscodeSession{
		ID: sid, MediaID: mediaID, Dir: dir, Start: startSec,
		CreatedAt: time.Now(), lastAccess: time.Now(),
		sourcePath: abs, cancel: cancel, done: make(chan struct{}), trace: trace, remux: remux,
	}
	t.sessions[sid] = s
	t.mu.Unlock()

	ready := make(chan error, 1)
	go run(runCtx, s, ready)
	select {
	case <-ctx.Done():
		t.Stop(sid)
		return nil, ctx.Err()
	case err := <-ready:
		if ctx.Err() != nil {
			t.Stop(sid)
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		return t.finishStart(ctx, s, reservationID != "")
	}
}

func (t *Transcoder) runSession(ctx context.Context, s *TranscodeSession, encoder string, ready chan<- error) {
	defer s.cancel()
	if !ValidGPUEncoder(encoder) || encoder == "" {
		encoder = "libx264"
	}
	publish := func() {
		s.Encoder = encoder
		ready <- nil
	}
	started, err := t.runEncoder(ctx, s, encoder, publish)
	if !started && err != nil && ctx.Err() == nil && encoder != "libx264" {
		s.trace.logf("event=gpu_fallback session=%s encoder=%s stage=start reason=%q", s.ID, encoder, err)
		s.CPUFallback = true
		encoder = "libx264"
		// A partial hardware playlist must never be read as CPU output.
		if err = os.RemoveAll(s.Dir); err == nil {
			err = os.MkdirAll(s.Dir, 0o755)
		}
		if err == nil {
			started, err = t.runEncoder(ctx, s, encoder, publish)
		}
	}

	t.finishSession(ctx, s, started, err, encoder != "libx264", ready)
}

func (t *Transcoder) finishSession(ctx context.Context, s *TranscodeSession, started bool, err error, hardware bool, ready chan<- error) {
	t.mu.Lock()
	active := t.sessions[s.ID] == s
	if active && !started {
		delete(t.sessions, s.ID)
	}
	if active && started && err != nil && hardware {
		s.hardwareFailed = true
	}
	delete(t.stopping, s.ID)
	close(s.done)
	t.mu.Unlock()
	if active && started && err != nil && hardware {
		s.trace.logf("event=gpu_fallback session=%s encoder=%s stage=playback reason=%q", s.ID, s.Encoder, err)
	}
	if !started {
		_ = os.RemoveAll(s.Dir)
		if !active || ctx.Err() != nil {
			err = errTranscodeStopped
		}
		ready <- err
	}
}

func (t *Transcoder) runEncoder(ctx context.Context, s *TranscodeSession, encoder string, publish func()) (bool, error) {
	input, output := transcodeVideoArgs(encoder)
	segmentSeconds := strconv.Itoa(hlsSegmentSeconds)
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, input...)
	args = append(args, "-ss", strconv.FormatFloat(s.Start, 'f', 2, 64), "-i", s.sourcePath, "-map", "0:v:0", "-map", audioMap(s.options.Audio))
	if s.options.Height > 0 {
		for i, arg := range output {
			if arg == "-vf" {
				output[i+1] = "scale=-2:min(ih\\," + strconv.Itoa(s.options.Height) + ")," + output[i+1]
			}
		}
	}
	args = append(args, output...)
	playlist := filepath.Join(s.Dir, "index.m3u8")
	args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+segmentSeconds+")",
		"-c:a", "aac", "-ac", "2", "-ar", "48000", "-sn", "-dn", "-f", "hls",
		"-hls_time", segmentSeconds, "-hls_list_size", "0", "-start_number", "0",
		"-hls_segment_filename", filepath.Join(s.Dir, "seg%05d.ts"), playlist)
	encoderCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(encoderCtx, t.ffmpeg, args...)
	hideChildWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		s.trace.logf("event=ffmpeg_start_failed session=%s encoder=%s error_type=%T", s.ID, encoder, err)
		return false, err
	}
	s.trace.logf("event=transcode_encoder session=%s encoder=%s", s.ID, encoder)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	failure := func(err error) error {
		if err == nil || ctx.Err() != nil {
			return ctx.Err()
		}
		detail := stderr.String()
		for _, path := range []string{s.sourcePath, s.Dir} {
			detail = strings.ReplaceAll(detail, path, "<path>")
			detail = strings.ReplaceAll(detail, filepath.ToSlash(path), "<path>")
		}
		detail = tailText(strings.TrimSpace(detail))
		s.trace.logf("event=ffmpeg_exit_failed session=%s encoder=%s error=%q stderr=%q", s.ID, encoder, err, detail)
		return fmt.Errorf("ffmpeg 失败: %v %s", err, detail)
	}
	timeout := 30 * time.Second
	if encoder != "libx264" {
		timeout = 12 * time.Second
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-exited:
			if err != nil || ctx.Err() != nil {
				return false, failure(err)
			}
			if _, err := os.Stat(playlist); err != nil {
				return false, fmt.Errorf("转码异常结束: %s", tailText(stderr.String()))
			}
			publish()
			return true, nil
		case <-ctx.Done():
			<-exited
			return false, ctx.Err()
		case <-ticker.C:
			if _, err := os.Stat(playlist); err == nil {
				publish()
				return true, failure(<-exited)
			}
		case <-deadline.C:
			cancel()
			<-exited
			s.trace.logf("event=ffmpeg_first_playlist_timeout session=%s encoder=%s", s.ID, encoder)
			return false, errors.New("转码启动超时")
		}
	}
}

func tailText(value string) string {
	if len(value) > 400 {
		return value[len(value)-400:]
	}
	return value
}

func (t *Transcoder) finishStart(ctx context.Context, s *TranscodeSession, reserved bool) (*TranscodeSession, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessions[s.ID] != s {
		return nil, errTranscodeStopped
	}
	if err := ctx.Err(); err != nil {
		t.killLocked(s, true)
		return nil, err
	}
	s.lastAccess = time.Now()
	// 启动响应未送达且取消请求丢失时，尽快回收未读取过媒体的会话。
	if reserved {
		s.unclaimedUntil = s.lastAccess.Add(transcodeUnclaimedTimeout)
	}
	return s, nil
}

var segNameRe = regexp.MustCompile(`^(index\.m3u8|seg\d+\.ts)$`)

// Serve 向客户端回传会话内的 playlist / 分片。
func (t *Transcoder) Serve(sid, name string) (string, error) {
	t.mu.Lock()
	s, ok := t.sessions[sid]
	failed := ok && s.hardwareFailed
	t.mu.Unlock()
	if !ok {
		return "", errors.New("转码会话不存在或已结束")
	}
	if (s.remux && name != remuxFilename) || (!s.remux && !segNameRe.MatchString(name)) {
		return "", errors.New("非法文件名")
	}
	if failed {
		return "", errGPUTranscodeFailed
	}
	return filepath.Join(s.Dir, name), nil
}

func (t *Transcoder) markRead(sid, name string) {
	t.mu.Lock()
	s := t.sessions[sid]
	if s == nil {
		t.mu.Unlock()
		return
	}
	s.lastAccess = time.Now()
	firstPlaylist := name == "index.m3u8" && !s.unclaimedUntil.IsZero()
	firstSegment := name != "index.m3u8" && !s.segmentRead
	s.unclaimedUntil = time.Time{}
	if firstSegment {
		s.segmentRead = true
	}
	t.mu.Unlock()
	if firstPlaylist || firstSegment {
		event := "hls_first_delivery"
		if s.remux {
			event = "remux_first_delivery"
		}
		s.trace.logf("event=%s session=%s file=%q elapsed_ms=%d", event, s.ID, name, time.Since(s.CreatedAt).Milliseconds())
	}
}

// Stop 结束会话并清理。
func (t *Transcoder) Stop(sid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.reservations, sid)
	if s, ok := t.sessions[sid]; ok {
		t.killLocked(s, true)
	}
}

// stopMatching cancels pending starts and waits for the matching FFmpeg
// processes to release their source files.
func (t *Transcoder) stopMatching(ctx context.Context, matches func(mediaID, sourcePath string) bool) error {
	t.mu.Lock()
	for id, reservation := range t.reservations {
		if matches(reservation.mediaID, "") {
			delete(t.reservations, id)
		}
	}
	var stopped []*TranscodeSession
	for _, session := range t.stopping {
		if matches(session.MediaID, session.sourcePath) {
			stopped = append(stopped, session)
		}
	}
	for _, session := range t.sessions {
		if matches(session.MediaID, session.sourcePath) {
			t.killLocked(session, true)
			stopped = append(stopped, session)
		}
	}
	t.mu.Unlock()
	for _, session := range stopped {
		select {
		case <-session.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (t *Transcoder) StopAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.sessions {
		t.killLocked(s, false)
	}
	clear(t.reservations)
}

func (t *Transcoder) Active() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sessions)
}

// killLocked 结束进程并延迟清理目录（持锁调用）。
func (t *Transcoder) killLocked(s *TranscodeSession, async bool) {
	delete(t.sessions, s.ID)
	if s.cancel != nil {
		select {
		case <-s.done:
		default:
			t.stopping[s.ID] = s
			s.cancel()
		}
	}
	dir := s.Dir
	if async {
		go func() {
			if s.done != nil {
				<-s.done
			}
			time.Sleep(2 * time.Second)
			_ = os.RemoveAll(dir)
		}()
	} else {
		_ = os.RemoveAll(dir)
	}
}
