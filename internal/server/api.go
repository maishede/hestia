package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"hestia/internal/index"
	"hestia/internal/progress"
)

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func qInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func qStr(r *http.Request, key string) string { return r.URL.Query().Get(key) }

// ---------- 用户端 ----------

func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	folders, media := s.store.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"name":         "Hestia",
		"version":      Version,
		"urls":         s.URLs(),
		"ffmpeg":       s.tc.FFmpegOK(),
		"ffmpegPath":   s.tc.FFmpeg,
		"ffprobe":      s.tc.FFprobeOK(),
		"totalFolders": folders,
		"totalMedia":   media,
	})
}

func (s *Server) handleRoots(w http.ResponseWriter, r *http.Request) {
	res := s.store.Roots(qInt(r, "page", 1), qInt(r, "size", 20), qStr(r, "sort"), qStr(r, "order"))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleActors(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]index.ActorSummary{"actors": s.store.Actors()})
}

func (s *Server) handleActorVideos(w http.ResponseWriter, r *http.Request) {
	res := s.store.ActorVideos(qStr(r, "actor"), qInt(r, "page", 1), qInt(r, "size", 20), qStr(r, "sort"), qStr(r, "order"))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleChildren(w http.ResponseWriter, r *http.Request) {
	res, err := s.store.Children(r.PathValue("id"), qInt(r, "folderPage", 1), qInt(r, "page", 1), qInt(r, "size", 20), qStr(r, "sort"), qStr(r, "order"))
	if err != nil {
		errJSON(w, http.StatusNotFound, "文件夹不存在")
		return
	}
	res.CanDelete = localLibraryAccess(r)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q, actor := qStr(r, "q"), qStr(r, "actor")
	sortKey, order := qStr(r, "sort"), qStr(r, "order")
	var res struct {
		index.SearchResult
		Collections *index.FolderPage `json:"collections,omitempty"`
	}
	res.SearchResult = s.store.SearchByActor(q, actor, qInt(r, "page", 1), qInt(r, "size", 20), sortKey, order)
	if actor == "" {
		folders := s.store.SearchFolders(q, qInt(r, "folderPage", 1), res.Size, sortKey, order)
		res.Collections = &folders
	}
	writeJSON(w, http.StatusOK, res)
}

// ensureProbed 返回带探测信息的媒体（必要时同步 ffprobe，仅视频），失败时已写响应并返回零值。
func (s *Server) ensureProbed(w http.ResponseWriter, r *http.Request, id string) (index.Media, string) {
	abs, m, err := s.store.ResolveMedia(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "媒体不存在")
		return index.Media{}, ""
	}
	// 图片会被 ffprobe 当成单帧视频（时长 0.024s 之类），导致前端误显示 0:00，跳过
	if m.Kind != index.KindVideo {
		return m, abs
	}
	if !m.Probed && s.tc.FFprobeOK() {
		ctx, endRead, ok := s.beginMediaRead(w, r, m.FolderID)
		if !ok {
			return index.Media{}, ""
		}
		defer endRead()
		lib, _ := s.store.GetLibrary(m.LibraryID)
		res, err := runFFprobe(ctx, s.tc.FFprobe, abs)
		if mediaReadCanceled(ctx, w, r) {
			return index.Media{}, ""
		}
		if err == nil {
			s.store.SetProbeResult(lib.Path, &m, &index.ProbeInfo{
				Duration: res.Duration, VCodec: res.VCodec, ACodec: res.ACodec,
				Width: res.Width, Height: res.Height, Subs: res.Subs,
			})
		}
	}
	return m, abs
}

func (s *Server) handleMediaDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, original := s.ensureProbed(w, r, id)
	if m.ID == "" {
		return
	}
	_, reason := DecidePlayback(m, r.UserAgent())
	originalStream := "/api/media/" + m.ID + "/stream"
	stream := originalStream
	compatible, hasCompatible := s.compat.readyItem(m.ID, original)
	if hasCompatible {
		stream = "/api/media/" + m.ID + "/compatible/" + compatible.Token
	}
	s.playbackTrace(r, id).logf("event=selected mode=%s reason=%q container=%q video=%q audio=%q width=%d height=%d probed=%t compatible=%t ua=%.256q",
		"direct", reason, m.Ext, m.VCodec, m.ACodec, m.Width, m.Height, m.Probed, hasCompatible, r.UserAgent())
	prev, next := s.store.Siblings(id)
	_, clearedAt := s.prog.ResumeState(id)
	folderName := ""
	canDelete := false
	if f, ok := s.store.GetFolder(m.FolderID); ok {
		folderName = f.Name
		canDelete = localLibraryAccess(r)
	}
	// 字幕：外挂（同名 srt/ass）+ 内嵌（文本轨）
	extSubs := []map[string]string{}
	for _, sub := range s.store.SubtitlesOfMedia(&m) {
		extSubs = append(extSubs, map[string]string{"id": sub.ID, "name": sub.Name + sub.Ext})
	}
	embSubs := []map[string]any{}
	for _, st := range m.EmbeddedSubs {
		if textSubCodecs[st.Codec] {
			embSubs = append(embSubs, map[string]any{"index": st.Index, "codec": st.Codec, "title": st.Title, "lang": st.Lang})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": m.ID, "kind": m.Kind.String(), "name": m.Name, "size": m.Size,
		"mtime": m.Mtime, "duration": m.Duration,
		"vcodec": m.VCodec, "acodec": m.ACodec, "width": m.Width, "height": m.Height,
		"folderId": m.FolderID, "canDelete": canDelete, "deleteCodeRequired": folderName != "" && !canDelete,
		"folderName":        folderName,
		"stream":            stream,
		"originalStream":    originalStream,
		"progressClearedAt": clearedAt,
		"playback": map[string]any{
			"mode": "direct", "reason": reason,
			"transcodeAvailable": s.tc.FFmpegOK(),
			"remuxAvailable":     s.tc.FFmpegOK() && s.tc.FFprobeOK(),
			"repairAudio":        needsPlaybackAudioRepair(m.ACodec),
			"compatible":         hasCompatible,
		},
		"subtitles": map[string]any{"external": extSubs, "embedded": embSubs},
		"prev":      prev, "next": next,
	})
}

func (s *Server) handleTranscodeReserve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, ok := s.store.GetMedia(id)
	if !ok {
		errJSON(w, http.StatusNotFound, "媒体不存在")
		return
	}
	ctx, endRead, ok := s.beginMediaRead(w, r, m.FolderID)
	if !ok {
		return
	}
	defer endRead()
	trace := s.playbackTrace(r, id)
	sid, err := s.tr.Reserve(id)
	if err != nil {
		trace.logf("event=transcode_reserve_failed status=%d", http.StatusServiceUnavailable)
		errJSON(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if mediaReadCanceled(ctx, w, r) {
		s.tr.Stop(sid)
		return
	}
	if err := writeJSON(w, http.StatusOK, map[string]string{"sessionId": sid}); err != nil {
		s.tr.Stop(sid)
		return
	}
	trace.logf("event=transcode_reserved session=%s", sid)
}

func (s *Server) handleTranscodeStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Start     float64 `json:"start"`
		SessionID string  `json:"sessionId"`
		playbackOptions
		ForceCPU bool `json:"forceCPU"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			errJSON(w, http.StatusBadRequest, "请求格式错误")
			return
		}
	}
	m, ok := s.store.GetMedia(id)
	if !ok {
		errJSON(w, http.StatusNotFound, "媒体不存在")
		return
	}
	ctx, endRead, ok := s.beginMediaRead(w, r, m.FolderID)
	if !ok {
		return
	}
	defer endRead()
	trace := s.playbackTrace(r, id)
	started := time.Now()
	trace.logf("event=transcode_requested position_s=%.2f", body.Start)
	encoder := ""
	if s.cfg != nil && !body.ForceCPU {
		cfg := s.cfg.Get()
		if cfg.GPUEnabled {
			var reason string
			encoder, reason = s.tr.gpu.detect(ctx, false).choose(cfg.GPUEncoder)
			if encoder == "" {
				if trace.logger == nil {
					trace = playbackTrace{logger: s.logger, attempt: "-", mediaID: id}
				}
				trace.logf("event=gpu_fallback stage=selection preferred=%q reason=%q", cfg.GPUEncoder, reason)
			}
		}
	}
	if !body.valid() {
		errJSON(w, 400, "Invalid playback options")
		return
	}
	sess, err := s.tr.startWithEncoder(ctx, id, body.Start, body.SessionID, trace, encoder, body.playbackOptions)
	if err != nil {
		if mediaReadCanceled(ctx, w, r) {
			trace.logf("event=transcode_canceled elapsed_ms=%d", time.Since(started).Milliseconds())
			return
		}
		if errors.Is(err, errReservationGone) || errors.Is(err, errTranscodeStopped) {
			trace.logf("event=transcode_failed status=%d reason=%q", http.StatusGone, err)
			errJSON(w, http.StatusGone, err.Error())
			return
		}
		trace.logf("event=transcode_failed status=%d elapsed_ms=%d", http.StatusServiceUnavailable, time.Since(started).Milliseconds())
		errJSON(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	trace.logf("event=hls_playlist_ready session=%s position_s=%.2f elapsed_ms=%d", sess.ID, sess.Start, time.Since(started).Milliseconds())
	if mediaReadCanceled(ctx, w, r) {
		s.tr.Stop(sess.ID)
		return
	}
	if err := writeJSON(w, http.StatusOK, map[string]any{
		"sessionId":   sess.ID,
		"url":         "/api/transcode/" + sess.ID + "/index.m3u8",
		"start":       sess.Start,
		"encoder":     sess.Encoder,
		"cpuFallback": sess.CPUFallback,
	}); err != nil {
		s.tr.Stop(sess.ID)
	}
}

func (s *Server) handleTranscodeFile(w http.ResponseWriter, r *http.Request) {
	sid, name := r.PathValue("sid"), r.PathValue("file")
	p, err := s.tr.Serve(sid, name)
	if err != nil {
		if errors.Is(err, errGPUTranscodeFailed) {
			w.Header().Set("Cache-Control", "no-store")
			errJSON(w, http.StatusGone, err.Error())
			return
		}
		errJSON(w, http.StatusNotFound, "转码会话不存在或已结束")
		return
	}
	f, err := os.Open(p)
	if err != nil {
		errJSON(w, http.StatusNotFound, "分片不存在")
		return
	}
	defer f.Close()
	if name == "index.m3u8" {
		manifest, err := io.ReadAll(f)
		if err != nil {
			errJSON(w, http.StatusInternalServerError, "无法读取转码清单")
			return
		}
		// 清单尚未结束时，客户端也应从本次转码的起点播放。
		if first, rest, ok := bytes.Cut(manifest, []byte("\n")); ok && string(bytes.TrimSuffix(first, []byte("\r"))) == "#EXTM3U" {
			manifest = append([]byte("#EXTM3U\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n"), rest...)
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		s.serveTranscodeContent(w, r, sid, name, time.Time{}, bytes.NewReader(manifest))
		return
	}
	st, err := f.Stat()
	if err != nil {
		errJSON(w, http.StatusInternalServerError, "无法读取转码分片")
		return
	}
	if name == remuxFilename {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Content-Type", "video/mp2t")
	}
	s.serveTranscodeContent(w, r, sid, name, st.ModTime(), f)
}

func (s *Server) serveTranscodeContent(w http.ResponseWriter, r *http.Request, sid, name string, modified time.Time, content io.ReadSeeker) {
	if r.Method != http.MethodGet {
		http.ServeContent(w, r, name, modified, content)
		return
	}
	response := &mediaReadResponse{ResponseWriter: w}
	http.ServeContent(response, r, name, modified, content)
	if (response.status == http.StatusOK || response.status == http.StatusPartialContent) &&
		response.written > 0 && !response.failed && r.Context().Err() == nil {
		s.tr.markRead(sid, name)
	}
}

type mediaReadResponse struct {
	http.ResponseWriter
	status  int
	written int64
	failed  bool
}

func (w *mediaReadResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mediaReadResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *mediaReadResponse) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.written += int64(n)
	w.failed = w.failed || err != nil || n != len(data)
	return n, err
}

// Preserve the underlying HTTP writer's fast path for file responses.
func (w *mediaReadResponse) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(w.ResponseWriter, r)
	w.written += n
	w.failed = w.failed || err != nil
	return n, err
}

func (s *Server) handleTranscodeStop(w http.ResponseWriter, r *http.Request) {
	s.tr.Stop(r.PathValue("sid"))
	w.WriteHeader(http.StatusNoContent)
}

// ---------- 播放进度（多设备同步，最后写入优先） ----------

func (s *Server) handleProgressSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaID   string  `json:"mediaId"`
		Position  float64 `json:"position"`
		ClearedAt *int64  `json:"clearedAt"`
		Duration  float64 `json:"duration"`
		Device    string  `json:"device"`
		Name      string  `json:"name"`
		Folder    string  `json:"folder"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MediaID == "" {
		errJSON(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if clearedAt, ok := s.prog.SetIfCurrent(progress.Entry{
		MediaID: body.MediaID, Position: body.Position, Duration: body.Duration,
		Device: body.Device, Name: body.Name, Folder: body.Folder,
	}, body.ClearedAt); !ok {
		writeJSON(w, http.StatusConflict, map[string]int64{"clearedAt": clearedAt})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProgressGet(w http.ResponseWriter, r *http.Request) {
	e, clearedAt := s.prog.ResumeState(r.PathValue("id"))
	if e.MediaID == "" {
		result := map[string]any{"position": 0, "updatedAt": 0}
		if clearedAt > 0 {
			result["clearedAt"] = clearedAt
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		progress.Entry
		ClearedAt int64 `json:"clearedAt,omitempty"`
	}{e, clearedAt})
}

func (s *Server) handleProgressRecent(w http.ResponseWriter, r *http.Request) {
	type card struct {
		progress.Entry
		CardCover string    `json:"cardCover"`
		Mtime     time.Time `json:"mtime"`
	}
	recent := s.prog.Recent(qInt(r, "n", 12))
	items := make([]card, 0, len(recent))
	for _, entry := range recent {
		media, folder, ok := s.store.RecentCard(entry.MediaID)
		if ok {
			entry.Name, entry.Folder = media.Name, folder
			items = append(items, card{Entry: entry, CardCover: media.CardCover, Mtime: media.Mtime})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleProgressDelete(w http.ResponseWriter, r *http.Request) {
	s.prog.Delete(r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProgressClear(w http.ResponseWriter, r *http.Request) {
	s.prog.Clear()
	w.WriteHeader(http.StatusNoContent)
}
