//go:build windows

package main

// Windows 桌面 GUI：WebView2 原生窗口加载内嵌控制台页面。
// 页面与后端只通过 127.0.0.1 随机端口的回环 HTTP 通信——
// 手机/局域网无法访问 GUI 接口，配置能力物理隔离在 PC 本机。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	webview2 "github.com/jchv/go-webview2"

	"hestia/internal/config"
	"hestia/internal/server"
)

const guiDPIAwarenessPerMonitorV2 = ^uintptr(3) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)

var (
	guiSetThreadDPIAwareness = tUser32.NewProc("SetThreadDpiAwarenessContext")
	guiGetWindowDPI          = tUser32.NewProc("GetDpiForWindow")
)

func runApp(a *app, finishStartup func()) {
	if err := a.srv.StartListener(); err != nil {
		a.logger.Printf("服务自启失败（可在窗口中手动启动）: %v", err)
	}
	runGUI(a, finishStartup)
}

// runGUI 在主线程运行 WebView2 窗口（阻塞直至窗口关闭）。
func runGUI(a *app, finishStartup func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Only the console thread uses per-monitor DPI. The startup window has its own drawing thread.
	if guiSetThreadDPIAwareness.Find() == nil {
		previousDPIContext, _, _ := guiSetThreadDPIAwareness.Call(guiDPIAwarenessPerMonitorV2)
		if previousDPIContext != 0 {
			defer guiSetThreadDPIAwareness.Call(previousDPIContext)
		}
	}
	previousLog := log.Writer()
	log.SetOutput(a.logger.Writer()) // Capture WebView2 runtime errors in the application log.
	defer log.SetOutput(previousLog)
	currentCopy := func() guiCopy { return guiLocales[guiLanguage(a.cfgM.Get().Language)] }
	startupError := func(detail string) {
		a.logger.Print("GUI 初始化失败: " + detail)
		finishStartup()
		copy := currentCopy()
		pTMessageBoxW.Call(0, t16(detail+"\n"+copy.startupHint), t16(copy.startupTitle), 0x10) // MB_ICONERROR
	}
	if exe, err := os.Executable(); err == nil {
		if message, err := os.ReadFile(filepath.Join(updateDir(exe), "last-error.txt")); err == nil {
			guiUpdater.fail(fmt.Errorf("上次更新失败：%s", strings.TrimSpace(string(message))))
		}
		go cleanupUpdateStages(exe)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		startupError(currentCopy().listenerFailed + ": " + err.Error())
		a.shutdown()
		return
	}
	var w webview2.WebView
	guiContext, cancelGUI := context.WithCancel(context.Background())
	defer cancelGUI()
	srv := &http.Server{
		Handler: buildGUIMux(a, func() {
			if w != nil {
				w.Dispatch(func() { w.Terminate() })
			}
		}),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return guiContext },
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx := make(chan struct{})
		go func() { _ = srv.Close(); close(shutdownCtx) }()
		select {
		case <-shutdownCtx:
		case <-time.After(2 * time.Second):
		}
	}()

	// WebView2 的用户数据也固定在 exe 同目录，不在系统盘留任何文件
	webviewStarted := time.Now()
	w = webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  filepath.Join(a.dataDir, "webview"),
		WindowOptions: webview2.WindowOptions{
			StartHidden: true,
		},
	})
	if w == nil {
		startupError(currentCopy().webviewFailed)
		a.shutdown()
		return
	}
	a.logger.Printf("WebView2 初始化耗时 %d 毫秒", time.Since(webviewStarted).Milliseconds())
	defer w.Destroy()
	const baseDPI = 96
	width, height := 620, 590 // Logical client size at 100% scaling.
	if guiGetWindowDPI.Find() == nil {
		if dpi, _, _ := guiGetWindowDPI.Call(uintptr(w.Window())); dpi != 0 {
			width = width * int(dpi) / baseDPI
			height = height * int(dpi) / baseDPI
		}
	}
	w.SetSize(width, height, webview2.HintNone)
	defer removeTray()
	pageStarted := time.Now()
	var mounted, ready, failed bool // All changes run on the WebView2 UI thread.
	locale, _ := json.Marshal(guiLanguage(a.cfgM.Get().Language))
	w.Init("window.hestiaConsoleLanguage = " + string(locale))
	w.Bind("guiLocaleChanged", func() {
		w.Dispatch(func() {
			if mounted && !failed {
				copy := currentCopy()
				w.SetTitle(copy.title)
				setTrayToolTip(copy.trayTip)
			}
		})
	})
	w.Bind("guiReady", func() {
		w.Dispatch(func() {
			if mounted || failed {
				return
			}
			mounted = true
			// 就绪后才注册托盘和窗口标题，避免提前唤醒隐藏窗口。
			setupWindowChrome(syscall.Handle(w.Window()), currentCopy)
			w.SetTitle(currentCopy().title)
			showGuiWindow()
			// A hidden WebView may throttle animation frames. Start checking after showing it.
			w.Eval("requestAnimationFrame(() => requestAnimationFrame(() => window.guiPainted()))")
		})
	})
	w.Bind("guiPainted", func() {
		if mounted && !ready && !failed {
			ready = true
			finishStartup()
			a.logger.Printf("GUI 窗口已就绪，页面加载耗时 %d 毫秒", time.Since(pageStarted).Milliseconds())
		}
	})
	timeout := time.AfterFunc(10*time.Second, func() {
		w.Dispatch(func() {
			if ready {
				return
			}
			failed = true
			copy := currentCopy()
			detail := copy.loadTimeout
			if mounted {
				pTShowWindow.Call(uintptr(w.Window()), swHide)
				detail = copy.paintTimeout
			}
			startupError(detail)
			w.Terminate()
		})
	})
	defer timeout.Stop()
	w.Navigate("http://" + ln.Addr().String() + "/")
	w.Run()
	cancelGUI()
	a.shutdown()
}

func buildGUIMux(a *app, quit func()) *http.ServeMux {
	mux := http.NewServeMux()

	// 内嵌控制台页面（web/gui）
	if guiFS, err := fs.Sub(webFiles, "web/gui"); err == nil {
		mux.Handle("/", http.FileServerFS(guiFS))
	}

	jwt := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(v)
	}
	jerrCode := func(w http.ResponseWriter, code, msg string) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
	}
	jerr := func(w http.ResponseWriter, msg string) { jerrCode(w, "operationFailed", msg) }
	body := func(w http.ResponseWriter, r *http.Request, dst any) bool {
		if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
			jerrCode(w, "invalidRequest", "请求格式错误")
			return false
		}
		return true
	}

	mux.HandleFunc("/gui/api/state", func(w http.ResponseWriter, r *http.Request) {
		jwt(w, guiState(a))
	})
	// Sensitive operations stay on the desktop-only listener and require a same-origin POST.
	requireLocalPost := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.Header.Get("Origin") != "http://"+r.Host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
		return true
	}
	var machine machineLoad
	scanSlot := make(chan struct{}, 1)
	mux.HandleFunc("POST /gui/api/monitor", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		report := a.srv.Monitor()
		report["load"] = machine.sample()
		jwt(w, report)
	})
	mux.HandleFunc("POST /gui/api/jobs/stop", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var body struct{ ID string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.ID == "" {
			http.Error(w, "invalid job", 400)
			return
		}
		a.tr.Stop(body.ID)
		jwt(w, true)
	})
	mux.HandleFunc("POST /gui/api/storage", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var body struct{ Check bool }
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if body.Check {
			select {
			case scanSlot <- struct{}{}:
				defer func() { <-scanSlot }()
			default:
				w.WriteHeader(409)
				return
			}
		}
		jwt(w, a.store.Storage(r.Context(), body.Check))
	})
	mux.HandleFunc("POST /gui/api/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var body struct{ Kind, Token string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || (body.Kind != "cache" && body.Kind != "compat") {
			http.Error(w, "invalid request", 400)
			return
		}
		jwt(w, a.srv.Cleanup(body.Kind, body.Token))
	})
	compatState := func(w http.ResponseWriter) {
		jwt(w, map[string]any{"queue": a.srv.CompatibilitySnapshot()})
	}
	mux.HandleFunc("POST /gui/api/compat/state", func(w http.ResponseWriter, r *http.Request) {
		if requireLocalPost(w, r) {
			compatState(w)
		}
	})
	mux.HandleFunc("POST /gui/api/compat/open", func(w http.ResponseWriter, r *http.Request) {
		if requireLocalPost(w, r) {
			a.srv.ImportCompatibilityHistory()
			compatState(w)
		}
	})
	mux.HandleFunc("POST /gui/api/compat/start", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		if err := a.srv.StartCompatibility(); err != nil {
			jerr(w, err.Error())
			return
		}
		compatState(w)
	})
	mux.HandleFunc("POST /gui/api/compat/stop", func(w http.ResponseWriter, r *http.Request) {
		if requireLocalPost(w, r) {
			a.srv.StopCompatibility()
			compatState(w)
		}
	})
	mux.HandleFunc("/gui/api/update/check", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		if _, err := guiUpdater.check(r.Context()); err != nil {
			jerr(w, err.Error())
			return
		}
		jwt(w, guiUpdater.snapshot())
	})
	mux.HandleFunc("/gui/api/update/install", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		if err := guiUpdater.start(quit); err != nil {
			jerr(w, err.Error())
			return
		}
		jwt(w, guiUpdater.snapshot())
	})
	mux.HandleFunc("/gui/api/toggle-service", func(w http.ResponseWriter, r *http.Request) {
		if a.srv.Running() {
			a.srv.StopListener()
			a.logger.Print("GUI：服务已停止")
		} else {
			if err := a.srv.StartListener(); err != nil {
				jerr(w, err.Error())
				return
			}
			a.logger.Print("GUI：服务已启动")
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/add", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Path string `json:"path"`
		}
		if !body(w, r, &b) {
			return
		}
		if b.Path == "" {
			jerrCode(w, "enterFolder", "请填写路径")
			return
		}
		abs := config.AbsPath(b.Path)
		fi, err := os.Stat(abs)
		if err != nil || !fi.IsDir() {
			jerrCode(w, "missingFolder", abs)
			return
		}
		err = a.cfgM.Update(func(c *config.Config) {
			for _, l := range c.Libraries {
				if equalFoldPath(config.AbsPath(l.Path), abs) {
					return
				}
			}
			c.Libraries = append(c.Libraries, config.Library{Path: abs, Label: fi.Name(), Enabled: true})
		})
		if err != nil {
			jerr(w, err.Error())
			return
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/remove", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ID string `json:"id"`
		}
		if !body(w, r, &b) {
			return
		}
		path := libPathByID(a, b.ID)
		if path == "" {
			jerrCode(w, "missingLibrary", "媒体库不存在")
			return
		}
		_ = a.cfgM.Update(func(c *config.Config) {
			out := c.Libraries[:0]
			for _, l := range c.Libraries {
				if config.AbsPath(l.Path) != path {
					out = append(out, l)
				}
			}
			c.Libraries = out
		})
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/toggle", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		}
		if !body(w, r, &b) {
			return
		}
		path := libPathByID(a, b.ID)
		if path == "" {
			jerrCode(w, "missingLibrary", "媒体库不存在")
			return
		}
		_ = a.cfgM.Update(func(c *config.Config) {
			for i := range c.Libraries {
				if config.AbsPath(c.Libraries[i].Path) == path {
					c.Libraries[i].Enabled = b.Enabled
				}
			}
		})
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/rescan", func(w http.ResponseWriter, r *http.Request) {
		go a.store.RescanAll()
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/port", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Port int `json:"port"`
		}
		if !body(w, r, &b) {
			return
		}
		if b.Port < 1 || b.Port > 65535 {
			jerrCode(w, "invalidPort", "端口取值 1-65535")
			return
		}
		if a.srv.Running() {
			if err := a.srv.RestartListener(a.cfgM.Get().Listen, b.Port); err != nil {
				jerr(w, err.Error())
				return
			}
		}
		if err := a.cfgM.Update(func(c *config.Config) { c.Port = b.Port }); err != nil {
			jerrCode(w, "saveSettingFailed", err.Error())
			return
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/autostart", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Enabled bool `json:"enabled"`
		}
		if !body(w, r, &b) {
			return
		}
		if err := a.cfgM.Update(func(c *config.Config) { c.AutoStart = b.Enabled }); err != nil {
			jerrCode(w, "saveSettingFailed", err.Error())
			return
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("POST /gui/api/covers/generate", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		encoder := json.NewEncoder(w)
		response := http.NewResponseController(w)
		started := false
		err := a.srv.GenerateCovers(r.Context(), func(progress server.CoverProgress) error {
			started = true
			if err := encoder.Encode(progress); err != nil {
				return err
			}
			return response.Flush()
		})
		switch {
		case err == nil, r.Context().Err() != nil:
		case errors.Is(err, server.ErrCoverGenerationRunning):
			jerrCode(w, "coverAlreadyRunning", "正在生成封面")
		case errors.Is(err, server.ErrCoverScanInProgress):
			jerrCode(w, "coverWaitForScan", "请等待媒体库扫描完成")
		default:
			a.logger.Printf("封面生成中断: %v", err)
			if !started {
				jerr(w, err.Error())
			}
		}
	})
	mux.HandleFunc("POST /gui/api/language", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var b struct {
			Language string `json:"language"`
		}
		if !body(w, r, &b) {
			return
		}
		if _, ok := guiLocales[b.Language]; !ok {
			jerrCode(w, "invalidLanguage", "不支持此语言")
			return
		}
		if err := a.cfgM.Update(func(c *config.Config) { c.Language = b.Language }); err != nil {
			jerrCode(w, "saveSettingFailed", err.Error())
			return
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("POST /gui/api/gpu/detect", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		result := a.tr.DetectGPU(r.Context())
		a.logger.Printf("GPU detection state=%s", result.State)
		for _, device := range result.Devices {
			a.logger.Printf("GPU detection encoder=%s device=%q driver=%q status=%s detail=%q", device.Encoder, device.Name, device.Driver, device.Status, device.Detail)
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("POST /gui/api/gpu/settings", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var b struct {
			Enabled *bool   `json:"enabled"`
			Encoder *string `json:"encoder"`
		}
		if !body(w, r, &b) {
			return
		}
		if b.Encoder != nil && !server.ValidGPUEncoder(*b.Encoder) {
			jerrCode(w, "invalidRequest", "不支持此编码器")
			return
		}
		if err := a.cfgM.Update(func(c *config.Config) {
			if b.Enabled != nil {
				c.GPUEnabled = *b.Enabled
			}
			if b.Encoder != nil {
				c.GPUEncoder = *b.Encoder
			}
		}); err != nil {
			jerrCode(w, "saveSettingFailed", err.Error())
			return
		}
		jwt(w, guiState(a))
	})
	mux.HandleFunc("POST /gui/api/gpu/driver", func(w http.ResponseWriter, r *http.Request) {
		if !requireLocalPost(w, r) {
			return
		}
		var b struct {
			Encoder string `json:"encoder"`
		}
		if !body(w, r, &b) {
			return
		}
		links := map[string]string{
			"h264_nvenc": "https://www.nvidia.com/en-us/drivers/",
			"h264_qsv":   "https://www.intel.com/content/www/us/en/support/detect.html",
			"h264_amf":   "https://www.amd.com/en/support/download/drivers.html",
		}
		url := links[b.Encoder]
		if url == "" {
			jerrCode(w, "invalidRequest", "不支持此编码器")
			return
		}
		shellOpen(url)
		jwt(w, struct{}{})
	})
	mux.HandleFunc("/gui/api/pickdir", func(w http.ResponseWriter, r *http.Request) {
		copy := guiLocales[guiLanguage(a.cfgM.Get().Language)]
		jwt(w, map[string]any{"path": pickFolderDialog(copy.pickFolder)})
	})
	mux.HandleFunc("/gui/api/open", func(w http.ResponseWriter, r *http.Request) {
		url := a.srv.LocalURL()
		if url == "" {
			jerrCode(w, "startServerFirst", "请先启动服务")
			return
		}
		openBrowser(url)
		jwt(w, guiState(a))
	})
	mux.HandleFunc("/gui/api/openlog", func(w http.ResponseWriter, r *http.Request) {
		logPath := filepath.Join(a.dataDir, "logs", "hestia.log")
		if _, err := os.Stat(logPath); err != nil { // 还没有日志文件时先落一条，保证能打开
			a.logger.Print("查看日志")
		}
		shellOpen(logPath)
		jwt(w, guiState(a))
	})
	return mux
}

func guiState(a *app) map[string]any {
	c := a.cfgM.Get()
	libs := a.store.Libraries()
	folders, media := a.store.Counts()
	libJSON := make([]map[string]any, 0, len(libs))
	for _, l := range libs {
		libJSON = append(libJSON, map[string]any{
			"id": l.ID, "label": l.Label, "path": l.Path,
			"enabled": l.Enabled, "scanning": l.Scanning,
			"files": l.Files, "dirs": l.Dirs, "lastErr": l.LastErr,
		})
	}
	urls := []string{}
	localURL := a.srv.LocalURL()
	running := localURL != ""
	if running {
		urls = a.srv.URLs()
	}
	return map[string]any{
		"running": running, "urls": urls, "localUrl": localURL,
		"activePort": a.srv.Port(),
		"update":     guiUpdater.snapshot(),
		"port":       c.Port, "autoStart": c.AutoStart,
		"language": guiLanguage(c.Language),
		"ffmpeg":   a.tc.FFmpegOK(), "ffmpegPath": a.tc.FFmpeg, "ffprobe": a.tc.FFprobeOK(),
		"gpu": a.tr.GPUStatus(), "gpuEnabled": c.GPUEnabled, "gpuEncoder": c.GPUEncoder,
		"scanning": a.store.AnyScanning(), "folders": folders, "media": media,
		"libs": libJSON,
	}
}

func libPathByID(a *app, id string) string {
	for _, l := range a.store.Libraries() {
		if l.ID == id {
			return config.AbsPath(l.Path)
		}
	}
	return ""
}

// equalFoldPath 路径比较（Windows 盘符大小写不敏感）。
func equalFoldPath(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
