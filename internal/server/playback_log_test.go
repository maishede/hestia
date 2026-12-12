package server

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hestia/internal/index"
)

func TestPlaybackDiagnosticsCorrelateStreamAndBrowserFailures(t *testing.T) {
	srv, root := libraryFixture(t, "Series/film.mp4")
	var logs bytes.Buffer
	srv.logger = log.New(&logs, "", 0)
	id := index.NewID(root, "Series/film.mp4")
	base := "/api/media/" + id
	const attempt = "4186d8d9e129abc4"

	detail := httptest.NewRequest(http.MethodGet, base, nil)
	detail.Header.Set("X-Hestia-Playback", attempt)
	srv.mux.ServeHTTP(httptest.NewRecorder(), detail)

	req := httptest.NewRequest(http.MethodGet, base+"/stream?attempt="+attempt, nil)
	req.Header.Set("Range", "bytes=900000-")
	res := httptest.NewRecorder()
	srv.mux.ServeHTTP(res, req)
	if res.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d", res.Code)
	}

	res = localLibraryRequest(srv, http.MethodPost, base+"/playback-event?attempt="+attempt,
		`{"event":"direct_error","code":4}`)
	if res.Code != http.StatusNoContent {
		t.Errorf("diagnostic status = %d, body = %q", res.Code, res.Body.String())
	}
	output := logs.String()
	for _, line := range []string{"event=selected mode=direct", "event=direct_http status=416", "event=direct_error code=4"} {
		if !strings.Contains(output, "attempt="+attempt+" media="+id+" "+line) {
			t.Errorf("missing correlated event %q in %q", line, output)
		}
	}
	if strings.Contains(output, root) || strings.Contains(output, "film.mp4") {
		t.Fatalf("playback log leaked a media path: %q", output)
	}
}

func TestPlaybackDiagnosticsRejectInvalidEvents(t *testing.T) {
	srv, root := libraryFixture(t, "film.mp4")
	var logs bytes.Buffer
	srv.logger = log.New(&logs, "", 0)
	base := "/api/media/" + index.NewID(root, "film.mp4") + "/playback-event"

	for _, tc := range []struct{ attempt, body string }{
		{"not-an-attempt", `{"event":"direct_error","code":4}`},
		{"4186d8d9e129abc4", `{"event":"arbitrary text"}`},
		{"4186d8d9e129abc4", `{"event":"play_rejected","detail":"https://example.com/video"}`},
		{"4186d8d9e129abc4", `{"event":"play_rejected","detail":"` + strings.Repeat("a", 1500) + `"}`},
	} {
		res := localLibraryRequest(srv, http.MethodPost, base+"?attempt="+tc.attempt, tc.body)
		if res.Code != http.StatusBadRequest {
			t.Errorf("invalid event status = %d, want 400", res.Code)
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("invalid events reached the log: %q", logs.String())
	}
}
