package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"hestia/internal/index"
)

func TestPlaybackRemuxPreservesVideoAndRepairsAudio(t *testing.T) {
	tc := DetectToolchain()
	if !tc.FFmpegOK() || !tc.FFprobeOK() {
		t.Skip("requires FFmpeg and FFprobe")
	}
	for _, name := range []string{"film.mp4", "film.mkv", "film.wmv"} {
		t.Run(name, func(t *testing.T) {
			srv, root := libraryFixture(t, name)
			path := filepath.Join(root, name)
			srv.tc = tc
			srv.tr = NewTranscoder(tc.FFmpeg, srv.dataDir, func(id string) (string, error) {
				source, _, err := srv.store.ResolveMedia(id)
				return source, err
			})
			t.Cleanup(srv.tr.Close)
			ctx := context.Background()
			args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=12",
				"-f", "lavfi", "-i", "sine=frequency=440", "-map", "0:v", "-map", "1:a", "-t", "1"}
			switch name {
			case "film.mp4":
				args = append(args, "-c:v", "libx265", "-threads:v", "2", "-x265-params", "pools=none:log-level=error", "-tag:v", "hev1", "-c:a", "aac")
			case "film.mkv":
				args = append(args, "-map", "1:a", "-c:v", "libx264", "-threads:v", "2", "-c:a:0", "aac", "-c:a:1", "ac3")
			case "film.wmv":
				args = append(args, "-c:v", "wmv2", "-c:a", "wmav2")
			}
			if out, err := gpuCommand(ctx, tc.FFmpeg, append(args, path)...); err != nil {
				t.Fatalf("fixture: %v %s", err, out)
			}
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			mediaURL := "/api/media/" + index.NewID(root, name)
			res := localLibraryRequest(srv, http.MethodPost, mediaURL+"/transcode/reserve", `{}`)
			var reply struct{ SessionID, URL string }
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &reply) != nil || reply.SessionID == "" {
				t.Fatalf("reserve: %d %s", res.Code, res.Body)
			}
			sid := reply.SessionID
			res = localLibraryRequest(srv, http.MethodPost, mediaURL+"/remux", `{"sessionId":"`+sid+`"}`)
			if name == "film.wmv" {
				if res.Code != http.StatusUnsupportedMediaType || srv.tr.Active() != 0 {
					t.Fatalf("video codec must go directly to H.264 after rejection: %d %s", res.Code, res.Body)
				}
				return
			}
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &reply) != nil || reply.URL == "" {
				t.Fatalf("remux: %d %s", res.Code, res.Body)
			}
			file := httptest.NewRequest(http.MethodGet, reply.URL, nil)
			file.Header.Set("Range", "bytes=0-127")
			res = httptest.NewRecorder()
			srv.mux.ServeHTTP(res, file)
			if res.Code != http.StatusPartialContent || res.Header().Get("Content-Type") != "video/mp4" ||
				res.Body.Len() != 128 || !bytes.Contains(res.Body.Bytes(), []byte("moov")) {
				t.Fatalf("fast-start MP4 range: %d %v", res.Code, res.Header())
			}
			out := filepath.Join(srv.dataDir, "transcode", sid, "playback.mp4")
			probe, err := runFFprobe(ctx, tc.FFprobe, out)
			if err != nil {
				t.Fatal(err)
			}
			if name == "film.mp4" {
				tag, err := gpuCommand(ctx, tc.FFprobe, "-v", "error", "-select_streams", "v:0",
					"-show_entries", "stream=codec_tag_string", "-of", "csv=p=0", out)
				if err != nil || probe.VCodec != "hevc" || string(bytes.TrimSpace(tag)) != "hvc1" || probe.ACodec != "aac" {
					t.Fatalf("expected hvc1 and AAC: %+v, tag %q (%v)", probe, tag, err)
				}
			} else if probe.VCodec != "h264" || len(probe.Audio) != 2 || probe.Audio[0].Codec != "aac" || probe.Audio[1].Codec != "aac" {
				t.Fatalf("expected original video and both AAC tracks: %+v", probe)
			}
			for _, stream := range []string{"0:v:0", "0:a:0"} {
				hash := func(file string) []byte {
					data, err := gpuCommand(ctx, tc.FFmpeg, "-v", "error", "-i", file,
						"-map", stream, "-f", "hash", "-")
					if err != nil {
						t.Fatalf("decode %s: %v %s", stream, err, data)
					}
					return data
				}
				if !bytes.Equal(hash(path), hash(out)) {
					t.Errorf("copied stream %s changed", stream)
				}
			}
			if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, original) {
				t.Fatalf("original changed: %v", err)
			}
		})
	}
}
