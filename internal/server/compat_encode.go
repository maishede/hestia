package server

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

var errCompatibilityTooLarge = errors.New("兼容版超过原片体积预算，已放弃此副本")

func compatibilitySizeLimit(source int64) int64 {
	// Allow for container overhead and short clips where the bitrate is less exact.
	return source + max(source/20, 64<<10)
}

func compatibilityAudioBitRate(audio audioProbeStream) int64 {
	if audio.Codec == "aac" && audio.BitRate > 0 {
		return audio.BitRate
	}
	return min(int64(max(audio.Channels, 1))*64_000, 512_000)
}

func compatibilityVideoBitRate(source *ProbeResult, size int64) (int64, error) {
	duration := source.Duration
	if duration <= 0 || math.IsInf(duration, 0) || math.IsNaN(duration) {
		return 0, errors.New("无法确定原片时长，无法计算兼容版体积预算")
	}
	available := int64(float64(size) * 8 * 0.95 / duration)
	for _, audio := range source.Audio {
		available -= compatibilityAudioBitRate(audio)
	}
	if len(source.Video) == 0 || available/int64(len(source.Video)) < 64_000 {
		return 0, errors.New("原片码率过低，无法在保留音轨和声道的同时控制兼容版体积")
	}
	return available / int64(len(source.Video)), nil
}

var compatibilityCUDA = []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}

func canDecodeCompatibilityOnCUDA(source *ProbeResult) bool {
	for _, track := range source.Video {
		if !((track.Codec == "hevc" || track.Codec == "h264" || track.Codec == "vc1" || track.Codec == "mpeg2video") &&
			track.PixFmt == "yuv420p" && track.Width%2 == 0 && track.Height%2 == 0) {
			return false
		}
	}
	return len(source.Video) != 0
}

func compatibilityEncodeArgs(encoder string, source *ProbeResult, size int64, cuda bool) (input, output []string, err error) {
	if encoder == "copy" {
		output = []string{"-c:v", "copy"}
	} else {
		rate, err := compatibilityVideoBitRate(source, size)
		if err != nil {
			return nil, nil, err
		}
		padding := "pad=ceil(iw/2)*2:ceil(ih/2)*2"
		output = []string{"-vf", padding, "-pix_fmt", "yuv420p"}
		switch encoder {
		case "h264_nvenc":
			if cuda {
				input, output = compatibilityCUDA, nil
			}
			output = append(output, "-c:v", encoder, "-preset", "p4", "-rc", "vbr")
		case "h264_qsv":
			input = []string{"-init_hw_device", "qsv=qs:hw,child_device_type=d3d11va", "-filter_hw_device", "qs"}
			output = []string{"-c:v", encoder, "-vf", padding + ",format=nv12,hwupload=extra_hw_frames=16", "-preset", "veryfast"}
		case "h264_amf":
			output = append(output, "-c:v", encoder, "-quality", "balanced", "-rc", "vbr_peak")
		default:
			output = append(output, "-c:v", "libx264", "-threads:v", "3", "-preset", "veryfast")
		}
		output = append(output, "-fps_mode", "passthrough", "-b:v", strconv.FormatInt(rate, 10),
			"-maxrate:v", strconv.FormatInt(rate*5/4, 10), "-bufsize:v", strconv.FormatInt(rate*2, 10))
	}
	output = append(output, "-c:a", "copy")
	for i, audio := range source.Audio {
		if audio.Codec != "aac" {
			output = append(output, fmt.Sprintf("-c:a:%d", i), "aac",
				fmt.Sprintf("-b:a:%d", i), strconv.FormatInt(compatibilityAudioBitRate(audio), 10))
		}
	}
	return input, output, nil
}
