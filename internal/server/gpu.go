package server

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

type GPUDevice struct {
	Name    string `json:"name"`
	Driver  string `json:"driver"`
	Encoder string `json:"encoder"`
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
}

type GPUStatus struct {
	State   string      `json:"state"`
	Devices []GPUDevice `json:"devices,omitempty"`
}

type gpuAdapter struct{ name, deviceID, driver string }

var gpuEncoders = []struct{ name, pciVendor string }{
	{"h264_nvenc", "VEN_10DE"},
	{"h264_qsv", "VEN_8086"},
	{"h264_amf", "VEN_1002"},
}

func ValidGPUEncoder(name string) bool {
	if name == "" {
		return true
	}
	for _, encoder := range gpuEncoders {
		if name == encoder.name {
			return true
		}
	}
	return false
}

type gpuProbe struct {
	mu     sync.Mutex
	ffmpeg string
	result GPUStatus
	done   chan struct{}
}

func (p *gpuProbe) snapshot() GPUStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done != nil {
		return GPUStatus{State: "checking", Devices: p.result.Devices}
	}
	if p.result.State == "" {
		return GPUStatus{State: "untested"}
	}
	return p.result
}

func (p *gpuProbe) detect(ctx context.Context, refresh bool) GPUStatus {
	p.mu.Lock()
	if p.done == nil && (refresh || p.result.State == "") {
		p.done = make(chan struct{})
		go p.run()
	}
	done := p.done
	p.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return GPUStatus{State: "checking"}
		}
	}
	return p.snapshot()
}

func (p *gpuProbe) run() {
	// A shared, bounded probe can finish even if the settings window closes.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result := detectGPUDevices(ctx, p.ffmpeg)
	p.mu.Lock()
	p.result = result
	close(p.done)
	p.done = nil
	p.mu.Unlock()
}

func detectGPUDevices(ctx context.Context, ffmpeg string) GPUStatus {
	if ffmpeg == "" {
		return GPUStatus{State: "ffmpegMissing"}
	}
	if runtime.GOOS != "windows" {
		return GPUStatus{State: "unsupportedPlatform"}
	}
	adapters, err := gpuAdapters()
	if err != nil {
		return GPUStatus{State: "inventoryFailed"}
	}

	listCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	available, err := gpuCommand(listCtx, ffmpeg, "-hide_banner", "-encoders")
	stop()
	if err != nil {
		return GPUStatus{State: "ffmpegFailed"}
	}
	encoders := make(map[string]bool)
	for _, line := range strings.Split(string(available), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0][0] == 'V' {
			encoders[fields[1]] = true
		}
	}

	result := GPUStatus{State: "noDevice"}
	for _, encoder := range gpuEncoders {
		var names, drivers []string
		for _, device := range adapters {
			if strings.Contains(strings.ToUpper(device.deviceID), encoder.pciVendor) {
				names = append(names, device.name)
				drivers = append(drivers, device.driver)
			}
		}
		if len(names) == 0 {
			continue
		}
		candidate := GPUDevice{Name: strings.Join(names, " / "), Driver: strings.Join(drivers, " / "), Encoder: encoder.name}
		if !encoders[encoder.name] {
			candidate.Status = "encoderMissing"
		} else {
			probeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			input, video := transcodeVideoArgs(encoder.name)
			args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, input...)
			args = append(args, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30", "-frames:v", "8", "-an")
			args = append(args, video...)
			detail, err := gpuCommand(probeCtx, ffmpeg, append(args, "-f", "null", "-")...)
			candidate.Status = "ready"
			if err != nil {
				candidate.Detail = tailText(strings.TrimSpace(string(detail)))
				candidate.Status = gpuProbeFailure(string(detail))
				if probeCtx.Err() != nil {
					candidate.Status = "timeout"
				}
			}
			stop()
		}
		result.Devices = append(result.Devices, candidate)
		result.State = "checked"
	}
	return result
}

func gpuCommand(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	hideChildWindow(cmd)
	return cmd.CombinedOutput()
}

func gpuProbeFailure(detail string) string {
	detail = strings.ToLower(detail)
	for _, term := range []string{"required nvenc api version", "minimum required nvidia driver", "cannot load nvencodeapi", "cannot load libnvidia-encode", "cannot load nvcuda", "driver version is insufficient", "amfrt64.dll"} {
		if strings.Contains(detail, term) {
			return "driver"
		}
	}
	if strings.Contains(detail, "device_busy") || strings.Contains(detail, "device is busy") {
		return "busy"
	}
	return "probeFailed"
}

func (s GPUStatus) choose(preferred string) (string, string) {
	var unavailable []string
	for _, device := range s.Devices {
		if preferred != "" && preferred != device.Encoder {
			continue
		}
		if device.Status == "ready" {
			return device.Encoder, ""
		}
		if preferred != "" {
			return "", device.Status
		}
		unavailable = append(unavailable, device.Encoder+"="+device.Status)
	}
	if len(unavailable) != 0 {
		return "", strings.Join(unavailable, ",")
	}
	if preferred != "" && s.State == "checked" {
		return "", "deviceNotFound"
	}
	return "", s.State
}

func transcodeVideoArgs(encoder string) (input, output []string) {
	const pad = "pad=ceil(iw/2)*2:ceil(ih/2)*2"
	switch encoder {
	case "h264_nvenc":
		return nil, []string{"-c:v", encoder, "-vf", pad, "-pix_fmt", "yuv420p",
			"-preset", "p4", "-rc", "vbr", "-cq", "23", "-b:v", "0", "-forced-idr", "1"}
	case "h264_qsv":
		return []string{"-init_hw_device", "qsv=qs:hw,child_device_type=d3d11va", "-filter_hw_device", "qs"},
			[]string{"-c:v", encoder, "-vf", pad + ",format=nv12,hwupload=extra_hw_frames=16",
				"-preset", "veryfast", "-global_quality", "23", "-forced_idr", "1"}
	case "h264_amf":
		return nil, []string{"-c:v", encoder, "-vf", pad, "-pix_fmt", "yuv420p",
			"-quality", "balanced", "-rc", "cqp", "-qp_i", "22", "-qp_p", "24", "-qp_b", "26"}
	default:
		return nil, []string{"-c:v", "libx264", "-vf", pad, "-pix_fmt", "yuv420p",
			"-preset", "veryfast", "-crf", "23"}
	}
}
