package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hestia/internal/config"
	"hestia/internal/index"
)

func TestCompatibilityQueueCollectsConfirmedFallbackOnce(t *testing.T) {
	srv, root := libraryFixture(t, "Series/film.mp4")
	id := index.NewID(root, "Series/film.mp4")
	send := func(attempt, event string, code int, detail string) {
		t.Helper()
		path := "/api/media/" + id + "/playback-event?attempt=" + attempt
		body := fmt.Sprintf(`{"event":%q,"code":%d,"detail":%q}`, event, code, detail)
		if r := localLibraryRequest(srv, http.MethodPost, path, body); r.Code != http.StatusNoContent {
			t.Fatalf("event %s returned %d", event, r.Code)
		}
	}
	send("1234567890abcdef", "direct_error", 4, "original")
	if count := len(srv.CompatibilitySnapshot().Items); count != 0 {
		t.Fatalf("a direct error alone queued %d items", count)
	}
	send("abcdef1234567890", "playing", 0, "hls")
	if count := len(srv.CompatibilitySnapshot().Items); count != 0 {
		t.Fatalf("unrelated HLS playback queued %d items", count)
	}
	send("1234567890abcdef", "playing", 0, "hls")
	send("abcdef1234567890", "direct_error", 4, "original")
	reloaded := newCompatibilityQueue(srv)
	items := reloaded.snapshot().Items
	if len(items) != 1 || items[0].ID != id || items[0].Status != "pending" {
		t.Fatalf("persisted items = %+v", items)
	}
}

func TestCompatibilityWorkerWithFFmpeg(t *testing.T) {
	if os.Getenv("HESTIA_TEST_COMPAT_FFMPEG") == "" {
		t.Skip("set HESTIA_TEST_COMPAT_FFMPEG to test with local FFmpeg")
	}
	tc := DetectToolchain()
	if !tc.FFmpegOK() || !tc.FFprobeOK() {
		t.Fatal("FFmpeg and FFprobe are required for the integration test")
	}
	srv, root := libraryFixture(t, "test-video.wmv", "test-copy.mkv", "test-nvdec.mp4")
	var logs bytes.Buffer
	srv.logger = log.New(&logs, "", 0)
	srv.tc = tc
	var err error
	srv.cfg, err = config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.cfg.Close)
	gpu := os.Getenv("HESTIA_TEST_COMPAT_GPU")
	if gpu != "" {
		if err := srv.cfg.Update(func(c *config.Config) { c.GPUEnabled, c.GPUEncoder = true, gpu }); err != nil {
			t.Fatal(err)
		}
	}
	srv.tr = NewTranscoder(tc.FFmpeg, srv.dataDir, nil)
	t.Cleanup(srv.tr.Close)
	t.Cleanup(srv.CloseCompatibility)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	originals := make(map[string][]byte)
	for _, kind := range []struct{ name, video, audio string }{
		{"test-video.wmv", "wmv2", "wmav2"},
		{"test-copy.mkv", "libx264", "aac"},
		{"test-nvdec.mp4", "libx264", "aac"},
	} {
		path := filepath.Join(root, kind.name)
		out, err := gpuCommand(ctx, tc.FFmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440", "-f", "lavfi", "-i", "sine=frequency=660", "-t", "3",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
			"-c:v", kind.video, "-c:a", kind.audio, "-ac:a:0", "2", "-ac:a:1", "1", path)
		if err != nil {
			t.Fatalf("build fixture: %v %s", err, out)
		}
		originals[kind.name], err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		srv.compat.enqueue(index.NewID(root, kind.name))
	}
	if err := srv.StartCompatibility(); err != nil {
		t.Fatal(err)
	}
	for srv.CompatibilitySnapshot().Active {
		select {
		case <-ctx.Done():
			t.Fatalf("conversion did not complete: %+v", srv.CompatibilitySnapshot())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if gpu == "h264_nvenc" {
		id := index.NewID(root, "test-nvdec.mp4")
		for _, line := range []string{
			"兼容转换编码完成 media=" + id + " encoder=h264_nvenc cuda=true",
			"兼容转换校验完成 media=" + id + " cuda=true",
		} {
			if !bytes.Contains(logs.Bytes(), []byte(line)) {
				t.Errorf("missing verified GPU stage %q in logs:\n%s", line, logs.String())
			}
		}
	}
	for _, item := range newCompatibilityQueue(srv).snapshot().Items {
		if item.Status != "ready" || item.Directory != root || !item.Adjacent {
			t.Fatalf("completed job = %+v", item)
		}
		want := "libx264"
		if gpu != "" {
			want = gpu
		}
		if filepath.Ext(item.Name) == ".mkv" {
			want = "copy"
		}
		if item.Encoder != want {
			t.Errorf("%s encoder = %s, want %s", item.Name, item.Encoder, want)
		}
		if item.OutputSize > compatibilitySizeLimit(int64(len(originals[item.Name]))) {
			t.Fatalf("%s grew from %d to %d bytes", item.Name, len(originals[item.Name]), item.OutputSize)
		}
		probe, err := runFFprobe(ctx, tc.FFprobe, item.outputPath())
		if err != nil || probe.VCodec != "h264" || probe.ACodec != "aac" || probe.Duration < 2.9 ||
			len(probe.Audio) != 2 || probe.Audio[0].Channels != 2 || probe.Audio[1].Channels != 1 {
			t.Fatalf("invalid compatibility MP4: %+v (%v)", probe, err)
		}
		original, err := os.ReadFile(filepath.Join(root, item.Name))
		if err != nil || !bytes.Equal(original, originals[item.Name]) {
			t.Fatalf("original %q changed (%v)", item.Name, err)
		}
		mediaURL := "/api/media/" + item.ID
		detail := localLibraryRequest(srv, http.MethodGet, mediaURL, "")
		var meta struct {
			Stream   string
			Playback struct{ Mode string }
		}
		if err := json.Unmarshal(detail.Body.Bytes(), &meta); err != nil || meta.Playback.Mode != "direct" ||
			meta.Stream != mediaURL+"/compatible/"+item.Token {
			t.Fatalf("expected compatible direct playback: %+v (%v)", meta, err)
		}
		req := httptest.NewRequest(http.MethodGet, meta.Stream, nil)
		req.Header.Set("Range", "bytes=0-127")
		res := httptest.NewRecorder()
		srv.mux.ServeHTTP(res, req)
		if res.Code != http.StatusPartialContent || res.Header().Get("Content-Type") != "video/mp4" ||
			res.Body.Len() != 128 || !bytes.Contains(res.Body.Bytes(), []byte("moov")) {
			t.Fatalf("fast-start MP4 range: status=%d, headers=%v, bytes=%d", res.Code, res.Header(), res.Body.Len())
		}
		t.Logf("%s: %s produced H.264/AAC MP4", item.Name, item.Encoder)
	}
	if len(srv.CompatibilitySnapshot().Items) != len(originals) {
		t.Fatal("queue lost a candidate")
	}
	if err := srv.store.RescanLibrary(srv.store.LibID(root)); err != nil {
		t.Fatal(err)
	}
	for _, item := range srv.CompatibilitySnapshot().Items {
		if _, found := srv.store.GetMedia(index.NewID(root, filepath.Base(item.outputPath()))); found {
			t.Fatal("compatible copy was duplicated in the media library")
		}
	}
}

func TestCompatibilityVideoBudgetReservesAudio(t *testing.T) {
	source := &ProbeResult{
		Duration: 60, Video: []videoProbeStream{{}},
		Audio: []audioProbeStream{{Codec: "aac", Channels: 2, BitRate: 128000}, {Codec: "ac3", Channels: 6}},
	}
	// 1.6 Mbit/s source, with 5% reserved for muxing and bitrate variation.
	rate, err := compatibilityVideoBitRate(source, 12_000_000)
	if err != nil || rate != 1_008_000 {
		t.Fatalf("video budget = %d, err = %v", rate, err)
	}
	if _, err := compatibilityVideoBitRate(source, 2_000_000); err == nil {
		t.Fatal("accepted a budget too small to retain both audio tracks")
	}
}

func TestCompatibilityRejectsMissingTracksAndTruncatedVideo(t *testing.T) {
	video := videoProbeStream{Codec: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, Frames: 240, Duration: 10}
	stereo := audioProbeStream{Codec: "aac", Channels: 2, Duration: 10}
	surround := audioProbeStream{Codec: "aac", Channels: 6, Duration: 10}
	source := &ProbeResult{Duration: 10, Video: []videoProbeStream{video}, Audio: []audioProbeStream{stereo, surround}}
	short := video
	short.Frames, short.Duration = 120, 5
	for _, output := range []*ProbeResult{
		{Duration: 10, Video: []videoProbeStream{video}, Audio: []audioProbeStream{stereo}},
		{Duration: 10, Video: []videoProbeStream{video}, Audio: []audioProbeStream{stereo, stereo}},
		{Duration: 10, Video: []videoProbeStream{short}, Audio: []audioProbeStream{stereo, surround}},
	} {
		if err := validateCompatibility(source, output); err == nil {
			t.Errorf("accepted incomplete output: %+v", output)
		}
	}
	if err := validateCompatibility(source, source); err != nil {
		t.Errorf("valid complete output: %v", err)
	}
}

func TestCompatibilityStreamPrefersVerifiedCopyAndRejectsStaleVersion(t *testing.T) {
	srv, root := libraryFixture(t, "Series/film.mp4")
	id := index.NewID(root, "Series/film.mp4")
	source, _, err := srv.store.ResolveMedia(id)
	if err != nil {
		t.Fatal(err)
	}
	q := srv.compat
	record := q.capture(id)
	finalDir := t.TempDir()
	token := "4186d8d9e129abc4"
	record.Directory, record.Token = finalDir, token
	record.Adjacent = true
	copyPath := record.outputPath()
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, []byte("compatible example"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	record.Status, record.Directory, record.Token, record.OutputSize = "ready", finalDir, token, 18
	record.OutputModified = info.ModTime().UnixNano()
	if err := q.update(record); err != nil {
		t.Fatal(err)
	}
	base := "/api/media/" + id
	getStream := func() string {
		t.Helper()
		var body struct{ Stream string }
		res := localLibraryRequest(srv, http.MethodGet, base, "")
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Stream
	}
	compatible := base + "/compatible/" + token
	if got := getStream(); got != compatible {
		t.Fatalf("selected stream = %q, want %q", got, compatible)
	}
	if res := localLibraryRequest(srv, http.MethodGet, compatible, ""); res.Code != http.StatusOK || res.Body.String() != "compatible example" {
		t.Fatalf("compatible stream = %d %q", res.Code, res.Body.String())
	}
	if err := os.WriteFile(source, []byte("changed original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := getStream(); got != base+"/stream" {
		t.Fatalf("stale copy stayed selected: %q", got)
	}
	if res := localLibraryRequest(srv, http.MethodGet, compatible, ""); res.Code != http.StatusNotFound {
		t.Fatalf("stale resource status = %d", res.Code)
	}
}
