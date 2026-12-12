package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (q *compatibilityQueue) run(ctx context.Context, jobs []compatibilityItem) {
	defer func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.cancel()
		close(q.done)
		q.cancel, q.done = nil, nil
		q.current, q.percent = "", -1
		q.verifying = false
	}()
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		q.mu.Lock()
		if q.items[job.ID].Source != job.Source {
			q.mu.Unlock()
			continue
		}
		job.Status, job.Error = "running", ""
		err := q.updateLocked(job)
		q.current, q.percent, q.verifying = job.Name, -1, false
		q.mu.Unlock()
		if err == nil {
			result, convertErr := q.convert(ctx, job)
			switch {
			case convertErr == nil:
				job = result
				job.Status = "ready"
			case ctx.Err() != nil:
				job.Status = "pending"
			default:
				job.Status, job.Error = "failed", convertErr.Error()
				q.log("兼容转换失败 media=%s error=%q", job.ID, convertErr)
			}
			err = q.update(job)
			if err != nil && job.Status == "ready" {
				_ = os.Remove(job.outputPath())
			}
		}
		q.mu.Lock()
		if err != nil {
			q.runError = err.Error()
			if q.items[job.ID].Status == "running" {
				job.Status = "pending"
				q.items[job.ID] = job
			}
			q.mu.Unlock()
			q.log("兼容队列保存失败: %v", err)
			return
		}
		if job.Status != "pending" {
			q.completed++
		}
		q.mu.Unlock()
	}
}

func (q *compatibilityQueue) convert(ctx context.Context, item compatibilityItem) (compatibilityItem, error) {
	original, media, err := q.s.store.ResolveMedia(item.ID)
	if err != nil {
		return item, errors.New("原片无法访问，请检查媒体库")
	}
	ctx, release, err := q.s.startMediaRead(ctx, media.FolderID)
	if err != nil {
		return item, err
	}
	defer release()
	// Hold the same folder read lease as the player during the conversion.
	if version, err := sourceVersion(original); err != nil || version != item.Source {
		return item, errors.New("原片已变化，重新播放后可收集新版本")
	}
	source, err := runFFprobe(ctx, q.s.tc.FFprobe, original)
	if err != nil || len(source.Video) == 0 {
		return item, errors.New("无法确认原片的视频和音轨信息")
	}
	directory := filepath.Dir(original)
	temp, err := os.CreateTemp(directory, ".hestia-partial-*.mp4")
	if err != nil {
		return item, err
	}
	tmp := temp.Name()
	temp.Close()
	defer os.Remove(tmp)

	encoder := ""
	if media.Ext != ".mp4" && canRemux(source) {
		encoder = "copy"
		err = q.makeMP4(ctx, item, original, tmp, encoder, source)
		if err != nil && ctx.Err() == nil {
			q.log("兼容转换换封装失败 media=%s error=%q", item.ID, err)
			encoder = ""
		}
	}
	if encoder == "" && ctx.Err() == nil {
		encoder = "libx264"
		if q.s.cfg != nil && q.s.tr != nil {
			if cfg := q.s.cfg.Get(); cfg.GPUEnabled {
				if hardware, why := q.s.tr.gpu.detect(ctx, false).choose(cfg.GPUEncoder); hardware != "" {
					encoder = hardware
				} else {
					q.log("兼容转换回退 CPU media=%s reason=%q", item.ID, why)
				}
			}
		}
		err = q.makeMP4(ctx, item, original, tmp, encoder, source)
		if err != nil && !errors.Is(err, errCompatibilityTooLarge) && ctx.Err() == nil && encoder != "libx264" {
			q.log("兼容转换回退 CPU media=%s encoder=%s error=%q", item.ID, encoder, err)
			encoder = "libx264"
			err = q.makeMP4(ctx, item, original, tmp, encoder, source)
		}
	}
	if ctx.Err() != nil {
		return item, ctx.Err()
	}
	if err != nil {
		return item, err
	}
	if version, err := sourceVersion(original); err != nil || version != item.Source {
		return item, errors.New("转换期间原片发生变化")
	}
	info, err := os.Stat(tmp)
	if err != nil || info.Size() == 0 {
		return item, errors.New("兼容版没有生成有效文件")
	}
	token := randSID()
	item.Directory, item.Token, item.Adjacent = directory, token, true
	if err := os.Rename(tmp, item.outputPath()); err != nil {
		return item, err
	}
	item.OutputSize, item.Encoder = info.Size(), encoder
	item.OutputModified = info.ModTime().UnixNano()
	q.log("兼容转换完成 media=%s encoder=%s bytes=%d", item.ID, encoder, info.Size())
	return item, nil
}

func canRemux(source *ProbeResult) bool {
	for _, video := range source.Video {
		if !compatibleVideo(video) || video.Width > 1920 || video.Height > 1080 {
			return false
		}
	}
	return len(source.Video) > 0
}

func compatibleVideo(video videoProbeStream) bool {
	return video.Codec == "h264" && (video.PixFmt == "yuv420p" || video.PixFmt == "yuvj420p")
}

func (q *compatibilityQueue) makeMP4(ctx context.Context, item compatibilityItem, source, dest, encoder string, original *ProbeResult) error {
	cuda := encoder == "h264_nvenc" && canDecodeCompatibilityOnCUDA(original)
	err := q.encodeMP4(ctx, item, source, dest, encoder, original, cuda)
	if err != nil && cuda && ctx.Err() == nil {
		q.log("兼容转换回退 CPU 解码 media=%s error=%q", item.ID, err)
		err = q.encodeMP4(ctx, item, source, dest, encoder, original, false)
	}
	if err != nil {
		return err
	}
	info, err := os.Stat(dest)
	if err != nil {
		return err
	}
	if info.Size() > compatibilitySizeLimit(item.Source.Size) {
		return fmt.Errorf("%w（原片 %d B，生成 %d B）", errCompatibilityTooLarge, item.Source.Size, info.Size())
	}
	verifyStart := time.Now()
	q.mu.Lock()
	q.percent, q.verifying = -1, true
	q.mu.Unlock()
	out, err := runFFprobe(ctx, q.s.tc.FFprobe, dest)
	if err != nil {
		return errors.New("无法读取生成文件的媒体信息")
	}
	if err := validateCompatibility(original, out); err != nil {
		return err
	}

	// Keep a complete decode check. Metadata alone can miss a damaged tail.
	verifyCUDA := encoder == "h264_nvenc" && canDecodeCompatibilityOnCUDA(out)
	err = q.verifyMP4(ctx, dest, verifyCUDA)
	if err != nil && verifyCUDA && ctx.Err() == nil {
		q.log("兼容转换回退 CPU 校验 media=%s error=%q", item.ID, err)
		verifyCUDA = false
		err = q.verifyMP4(ctx, dest, false)
	}
	if err != nil {
		return err
	}
	q.log("兼容转换校验完成 media=%s cuda=%t elapsed_ms=%d", item.ID, verifyCUDA, time.Since(verifyStart).Milliseconds())
	return nil
}

func (q *compatibilityQueue) encodeMP4(ctx context.Context, item compatibilityItem, source, dest, encoder string, original *ProbeResult, cuda bool) error {
	input, output, err := compatibilityEncodeArgs(encoder, original, item.Source.Size, cuda)
	if err != nil {
		return err
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-y", "-progress", "pipe:1", "-nostats",
		"-threads", "2", "-filter_threads", "1"}
	args = append(args, input...)
	args = append(args, "-i", source, "-map", "0:V", "-map", "0:a?", "-sn", "-dn")
	args = append(args, output...)
	args = append(args, "-movflags", "+faststart", "-f", "mp4", dest)
	cmd := exec.CommandContext(ctx, q.s.tc.FFmpeg, args...)
	backgroundCompatibilityProcess(cmd)
	progress, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	start := time.Now()
	q.log("兼容转换开始 media=%s encoder=%s cuda=%t source_bytes=%d", item.ID, encoder, cuda, item.Source.Size)
	q.mu.Lock()
	q.percent, q.verifying = -1, false
	q.mu.Unlock()
	scanner := bufio.NewScanner(progress)
	for scanner.Scan() {
		value, ok := strings.CutPrefix(scanner.Text(), "out_time_us=")
		if !ok || original.Duration <= 0 {
			continue
		}
		us, err := strconv.ParseFloat(value, 64)
		if err == nil {
			value := min(99, max(0, int(us/original.Duration/10000)))
			q.mu.Lock()
			q.percent = value
			q.mu.Unlock()
		}
	}
	if err := cmd.Wait(); err != nil {
		detail := stderr.String()
		for _, path := range []string{source, dest} {
			detail = strings.ReplaceAll(detail, path, "<path>")
			detail = strings.ReplaceAll(detail, filepath.ToSlash(path), "<path>")
		}
		return fmt.Errorf("FFmpeg %v: %s", err, tailText(strings.TrimSpace(detail)))
	}
	q.log("兼容转换编码完成 media=%s encoder=%s cuda=%t elapsed_ms=%d", item.ID, encoder, cuda, time.Since(start).Milliseconds())
	return nil
}

func (q *compatibilityQueue) verifyMP4(ctx context.Context, dest string, cuda bool) error {
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-err_detect", "explode", "-threads", "2"}
	if cuda {
		args = append(args, compatibilityCUDA...)
	}
	args = append(args, "-i", dest, "-map", "0:V", "-map", "0:a?", "-fps_mode", "passthrough", "-f", "null", "-")
	cmd := exec.CommandContext(ctx, q.s.tc.FFmpeg, args...)
	backgroundCompatibilityProcess(cmd)
	if output, err := cmd.CombinedOutput(); err != nil {
		detail := strings.ReplaceAll(string(output), dest, "<path>")
		detail = strings.ReplaceAll(detail, filepath.ToSlash(dest), "<path>")
		return fmt.Errorf("兼容版未通过完整解码检查: %w %s", err, tailText(strings.TrimSpace(detail)))
	}
	return nil
}

func validateCompatibility(original, output *ProbeResult) error {
	if len(output.Video) != len(original.Video) || len(output.Audio) != len(original.Audio) {
		return errors.New("兼容版的视频轨或音轨数量与原片不一致")
	}
	if shortened(original.Duration, output.Duration) {
		return errors.New("兼容版的时长短于原片")
	}
	for i, track := range output.Video {
		src := original.Video[i]
		if !compatibleVideo(track) || track.Width < src.Width || track.Height < src.Height ||
			shortened(src.Duration, track.Duration) || (src.Frames > 0 && track.Frames > 0 && track.Frames < src.Frames) {
			return fmt.Errorf("兼容版第 %d 条视频轨未通过格式或完整性检查", i+1)
		}
	}
	for i, track := range output.Audio {
		src := original.Audio[i]
		if track.Codec != "aac" || track.Channels != src.Channels || shortened(src.Duration, track.Duration) {
			return fmt.Errorf("兼容版第 %d 条音轨的编码、声道或时长不符合要求", i+1)
		}
	}
	return nil
}

func shortened(original, output float64) bool {
	return original > 0 && output < original-1
}
