package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strconv"
	"time"

	"hestia/internal/index"
)

func (s *Server) catalog(w http.ResponseWriter, r *http.Request) {
	var q index.CatalogQuery
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&q) != nil {
		errJSON(w, 400, "Invalid filters")
		return
	}
	items, total := s.store.Catalog(q)
	writeJSON(w, 200, map[string]any{"items": items, "total": total})
}

var previewSlots = make(chan struct{}, 2)

func (s *Server) inspectMedia(w http.ResponseWriter, r *http.Request) {
	path, m, err := s.store.ResolveMedia(r.PathValue("id"))
	if err != nil || m.Kind != index.KindVideo {
		http.NotFound(w, r)
		return
	}
	ctx, release, ok := s.beginMediaRead(w, r, m.FolderID)
	if !ok {
		return
	}
	defer release()
	select {
	case previewSlots <- struct{}{}:
		defer func() { <-previewSlots }()
	default:
		w.WriteHeader(429)
		return
	}
	if r.PathValue("feature") == "audio" {
		p, err := runFFprobe(ctx, s.tc.FFprobe, path)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		writeJSON(w, 200, p.Audio)
		return
	}
	if r.PathValue("feature") != "preview" {
		http.NotFound(w, r)
		return
	}
	sec, err := strconv.Atoi(r.URL.Query().Get("at"))
	if err != nil || sec < 0 || sec > 604800 || sec%10 != 0 {
		w.WriteHeader(400)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.tc.FFmpeg, "-nostdin", "-loglevel", "error", "-ss", strconv.Itoa(sec), "-threads", "1", "-i", path, "-frames:v", "1", "-vf", "scale=192:108:force_original_aspect_ratio=decrease", "-f", "image2pipe", "-vcodec", "mjpeg", "-threads", "1", "-")
	hideChildWindow(cmd)
	data, err := cmd.Output()
	if err != nil || len(data) == 0 {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=600")
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
}

func audioMap(track int) string {
	if track == 0 {
		return "0:a:0?"
	}
	return "0:a:" + strconv.Itoa(track)
}

type playbackOptions struct{ Audio, Height int }

func (o playbackOptions) valid() bool {
	return o.Audio >= 0 && o.Audio <= 127 && (o.Height == 0 || o.Height == 480 || o.Height == 720 || o.Height == 1080)
}
