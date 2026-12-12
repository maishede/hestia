package server

import (
	"encoding/json"
	"io"
	"log"
	"mime"
	"net/http"
	"regexp"
)

var playbackAttemptPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
var playbackDetailPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{0,64}$`)
var playbackMediaPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{12}$`)

type playbackTrace struct {
	logger  *log.Logger
	attempt string
	mediaID string
}

func (s *Server) playbackTrace(r *http.Request, mediaID string) playbackTrace {
	attempt := r.Header.Get("X-Hestia-Playback")
	if attempt == "" {
		attempt = r.URL.Query().Get("attempt")
	}
	if !playbackAttemptPattern.MatchString(attempt) || !playbackMediaPattern.MatchString(mediaID) {
		return playbackTrace{}
	}
	return playbackTrace{logger: s.logger, attempt: attempt, mediaID: mediaID}
}

func (t playbackTrace) logf(format string, args ...any) {
	if t.logger != nil {
		t.logger.Printf("playback attempt=%s media=%s "+format, append([]any{t.attempt, t.mediaID}, args...)...)
	}
}

func (s *Server) handlePlaybackEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetMedia(id); !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	trace := s.playbackTrace(r, id)
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if trace.attempt == "" || contentType != "application/json" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var event struct {
		Event  string `json:"event"`
		Code   int    `json:"code"`
		Detail string `json:"detail"`
		Source int    `json:"source"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&event) != nil || decoder.Decode(new(any)) != io.EOF ||
		!validPlaybackEvent(event.Event) || !playbackDetailPattern.MatchString(event.Detail) ||
		event.Code < 0 || event.Code > 599 || event.Source < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	trace.logf("event=%s code=%d detail=%q source=%d", event.Event, event.Code, event.Detail, event.Source)
	s.compat.observe(id, trace.attempt, event.Event, event.Code, event.Detail)
	w.WriteHeader(http.StatusNoContent)
}

func validPlaybackEvent(event string) bool {
	switch event {
	case "direct_error", "native_hls_error", "hls_error", "play_rejected", "media_ready",
		"playing", "transcode_wait", "transcode_request_error":
		return true
	}
	return false
}
