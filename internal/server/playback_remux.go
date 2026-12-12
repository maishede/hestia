package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const remuxFilename = "playback.mp4"

var errVideoNeedsEncoding = errors.New("原视频编码需要转码")

func needsPlaybackAudioRepair(codec string) bool {
	switch codec {
	case "dts", "truehd", "wmav1", "wmav2", "wmapro", "wmalossless":
		return true
	}
	return false
}

func (s *Server) handlePlaybackRemux(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		SessionID string `json:"sessionId"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || body.SessionID == "" {
		errJSON(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	m, ok := s.store.GetMedia(id)
	if !ok {
		errJSON(w, http.StatusNotFound, "媒体不存在")
		return
	}
	if s.tr == nil || !s.tc.FFmpegOK() || !s.tc.FFprobeOK() {
		errJSON(w, http.StatusServiceUnavailable, "换封装需要 FFmpeg 和 FFprobe")
		return
	}
	ctx, endRead, ok := s.beginMediaRead(w, r, m.FolderID)
	if !ok {
		return
	}
	defer endRead()
	trace := s.playbackTrace(r, id)
	sess, err := s.tr.startSession(ctx, id, 0, body.SessionID, trace, true, func(ctx context.Context, sess *TranscodeSession, ready chan<- error) {
		s.tr.runRemuxSession(ctx, sess, s.tc.FFprobe, ready)
	})
	if mediaReadCanceled(ctx, w, r) {
		if sess != nil {
			s.tr.Stop(sess.ID)
		}
		return
	}
	if err != nil {
		status := http.StatusServiceUnavailable
		switch {
		case errors.Is(err, errVideoNeedsEncoding):
			status = http.StatusUnsupportedMediaType
		case errors.Is(err, errReservationGone), errors.Is(err, errTranscodeStopped):
			status = http.StatusGone
		}
		trace.logf("event=remux_unavailable status=%d", status)
		errJSON(w, status, "无法换封装播放")
		return
	}
	if err := writeJSON(w, http.StatusOK, map[string]string{
		"sessionId": sess.ID, "url": "/api/transcode/" + sess.ID + "/" + remuxFilename,
	}); err != nil {
		s.tr.Stop(sess.ID)
	}
}

func (t *Transcoder) runRemuxSession(ctx context.Context, s *TranscodeSession, ffprobe string, ready chan<- error) {
	defer s.cancel()
	err := t.makePlaybackMP4(ctx, s, ffprobe)
	if err == nil {
		ready <- nil
	}
	t.finishSession(ctx, s, err == nil, err, false, ready)
}

func (t *Transcoder) makePlaybackMP4(parent context.Context, s *TranscodeSession, ffprobe string) error {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	probe, err := runFFprobe(ctx, ffprobe, s.sourcePath)
	if err != nil {
		return err
	}
	if len(probe.Video) == 0 || (!compatibleVideo(probe.Video[0]) &&
		!(probe.VCodec == "hevc" && (probe.PixFmt == "yuv420p" || probe.PixFmt == "yuv420p10le"))) {
		return errVideoNeedsEncoding
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-i", s.sourcePath,
		"-map", "0:V:0", "-map", "0:a?", "-c", "copy", "-sn", "-dn"}
	if probe.VCodec == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}
	audioConverted := 0
	for i, audio := range probe.Audio {
		if audio.Codec != "aac" {
			track := strconv.Itoa(i)
			args = append(args, "-c:a:"+track, "aac", "-b:a:"+track, strconv.FormatInt(compatibilityAudioBitRate(audio), 10))
			audioConverted++
		}
	}
	tmp := filepath.Join(s.Dir, "partial.mp4")
	args = append(args, "-movflags", "+faststart", "-f", "mp4", tmp)
	cmd := exec.CommandContext(ctx, t.ffmpeg, args...)
	backgroundCompatibilityProcess(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	if err := cmd.Run(); err != nil {
		detail := strings.NewReplacer(s.sourcePath, "<source>", filepath.ToSlash(s.sourcePath), "<source>", tmp, "<output>", filepath.ToSlash(tmp), "<output>").Replace(stderr.String())
		s.trace.logf("event=remux_failed session=%s stderr=%q elapsed_ms=%d", s.ID, tailText(strings.TrimSpace(detail)), time.Since(started).Milliseconds())
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.Dir, remuxFilename)); err != nil {
		return err
	}
	s.trace.logf("event=remux_ready session=%s video=%s audio_converted=%d elapsed_ms=%d", s.ID, probe.VCodec, audioConverted, time.Since(started).Milliseconds())
	return nil
}
