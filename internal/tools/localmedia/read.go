package localmedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"strconv"
	"strings"

	"github.com/term-llm/term-llm/internal/procutil"
)

const (
	maxIntervalMS  = 12_000
	maxFPS         = 12
	maxFrames      = 12
	maxDimension   = 640
	maxOutputBytes = 2 << 20 // combined JPEG + WAV, before base64
	audioRate      = 24_000
	audioBytesMS   = audioRate * 2 / 1000
)

var errRange = errors.New("invalid sample range")

type sampleRequest struct {
	StartMS, EndMS      int64
	FPS                 int
	MaxWidth, MaxHeight int
	Audio               bool
}

func (r sampleRequest) frameCount() int {
	return int(((r.EndMS-r.StartMS)*int64(r.FPS) + 999) / 1000)
}

func (r sampleRequest) validate() error {
	if r.FPS == 0 && !r.Audio {
		return fmt.Errorf("%w: request frames, audio, or both", errRange)
	}
	if r.StartMS < 0 || r.EndMS <= r.StartMS || r.EndMS > maxSourceMS || r.EndMS-r.StartMS > maxIntervalMS {
		return fmt.Errorf("%w: require 0 <= start_ms < end_ms <= %d, with an interval up to %d ms", errRange, maxSourceMS, maxIntervalMS)
	}
	if r.FPS < 0 || r.FPS > maxFPS || r.frameCount() > maxFrames {
		return fmt.Errorf("%w: fps must be 0–%d and the interval must request at most %d frames", errRange, maxFPS, maxFrames)
	}
	if r.MaxWidth < 1 || r.MaxHeight < 1 || r.MaxWidth > maxDimension || r.MaxHeight > maxDimension {
		return fmt.Errorf("%w: max_width and max_height must be 1–%d", errRange, maxDimension)
	}
	return nil
}

type sampleFrame struct {
	AtMS          int64
	Width, Height int
	JPEG          []byte
}

type mediaSamples struct {
	Frames          []sampleFrame
	WAV             []byte
	AudioDurationMS int64
}

func (s *sourceFile) readSamples(ctx context.Context, m metadata, r sampleRequest) (mediaSamples, error) {
	if err := r.validate(); err != nil {
		return mediaSamples{}, err
	}
	// Streaming WebM often omits the duration. The absolute and per-read
	// limits above still apply, and the decoder can return a partial interval.
	if m.DurationMS > 0 && r.EndMS > m.DurationMS {
		return mediaSamples{}, fmt.Errorf("%w: end_ms exceeds the source duration", errRange)
	}
	var out mediaSamples
	remaining := maxOutputBytes
	if m.Audio != nil && r.Audio {
		pcm, err := s.readPCM(ctx, m.Audio.Index, r, m.DurationMS > 0)
		if err != nil {
			return mediaSamples{}, err
		}
		if len(pcm) > 0 {
			out.WAV = wave(pcm)
			out.AudioDurationMS = int64((len(pcm) + audioBytesMS - 1) / audioBytesMS)
			remaining -= len(out.WAV)
		}
	}
	if m.Video != nil && r.FPS > 0 {
		frames, err := s.readFrames(ctx, m.Video, r, remaining)
		if err != nil {
			return mediaSamples{}, err
		}
		out.Frames = frames
	}
	return out, nil
}

func seconds(ms int64) string { return fmt.Sprintf("%d.%03d", ms/1000, ms%1000) }

func (s *sourceFile) readInput(r sampleRequest, index int) []string {
	args := append([]string{"-nostdin", "-xerror", "-filter_threads", "1"}, s.inputOptions()...)
	return append(args, "-noautorotate", "-ss", seconds(r.StartMS), "-i", "fd:",
		"-map", "0:"+strconv.Itoa(index), "-t", seconds(r.EndMS-r.StartMS), "-threads", "1")
}

func (s *sourceFile) readPCM(ctx context.Context, index int, r sampleRequest, pad bool) ([]byte, error) {
	span := r.EndMS - r.StartMS
	filter := "aresample=24000:async=1:first_pts=0"
	if pad {
		filter += ",apad=whole_dur=" + seconds(span)
	}
	args := append(s.readInput(r, index), "-vn", "-sn", "-dn", "-af", filter,
		"-ac", "1", "-ar", "24000", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	return s.run(ctx, "ffmpeg", int(span)*audioBytesMS, nil, args...)
}

func (s *sourceFile) readFrames(ctx context.Context, stream *streamInfo, r sampleRequest, budget int) ([]sampleFrame, error) {
	w, h := stream.Width, stream.Height
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 || w*h > 1<<24 {
		return nil, fmt.Errorf("source video exceeds the supported pixel dimensions or has unknown dimensions")
	}
	w, h = fit(w, h, r.MaxWidth, r.MaxHeight)
	// Sample on a regular grid without padding *before* the first video PTS.
	// The framecrc side channel provides the actual grid PTS of each returned
	// frame, so even delayed tracks are not mislabeled as having started at 0.
	args := append(s.readInput(r, stream.Index), "-an", "-sn", "-dn", "-vf",
		fmt.Sprintf("trim=end=%s,fps=fps=%d:round=up:eof_action=pass,scale=%d:%d,setsar=1",
			seconds(r.EndMS-r.StartMS), r.FPS, w, h),
		"-frames:v", strconv.Itoa(r.frameCount()), "-fps_mode", "passthrough", "-enc_time_base", fmt.Sprintf("1:%d", r.FPS),
		"-pix_fmt", "rgb24", "-c:v", "rawvideo", "-f", "tee", "[f=rawvideo]pipe:1|[f=framecrc]pipe:2")
	trace := procutil.NewLimitedBuffer(8192)
	raw, err := s.run(ctx, "ffmpeg", r.frameCount()*w*h*3, trace, args...)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if trace.Truncated() {
		return nil, fmt.Errorf("frame timing exceeded the output limit")
	}
	times, err := frameTimes(trace.String(), r)
	if err != nil {
		return nil, err
	}
	return encodeFrames(ctx, raw, w, h, times, budget)
}

func frameTimes(trace string, r sampleRequest) ([]int64, error) {
	var times []int64
	var timeBaseOK bool
	for _, line := range strings.Split(strings.TrimSpace(trace), "\n") {
		if value, ok := strings.CutPrefix(line, "#tb 0: "); ok {
			timeBaseOK = value == fmt.Sprintf("1/%d", r.FPS)
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",") // stream, DTS, PTS, duration, size, CRC
		if !timeBaseOK || len(fields) < 6 || strings.TrimSpace(fields[0]) != "0" {
			return nil, fmt.Errorf("invalid frame timing from ffmpeg")
		}
		pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		if err != nil || pts < 0 || pts >= int64(r.frameCount()) {
			return nil, fmt.Errorf("frame timestamp is outside the requested interval")
		}
		at := r.StartMS + pts*1000/int64(r.FPS)
		if len(times) > 0 && times[len(times)-1] >= at {
			return nil, fmt.Errorf("out-of-order frame timestamps from ffmpeg")
		}
		times = append(times, at)
	}
	return times, nil
}

func fit(w, h, maxW, maxH int) (int, int) {
	if w > maxW {
		w, h = maxW, max(1, h*maxW/w)
	}
	if h > maxH {
		w, h = max(1, w*maxH/h), maxH
	}
	return w, h
}

func encodeFrames(ctx context.Context, raw []byte, w, h int, times []int64, budget int) ([]sampleFrame, error) {
	size := w * h * 3
	if len(raw) != size*len(times) {
		return nil, fmt.Errorf("raw video frames do not match frame timestamps")
	}
	frames := make([]sampleFrame, 0, len(raw)/size)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for offset := 0; offset < len(raw); offset += size {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for src, dst := offset, 0; src < offset+size; src, dst = src+3, dst+4 {
			copy(img.Pix[dst:dst+3], raw[src:src+3])
			img.Pix[dst+3] = 255
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 78}); err != nil {
			return nil, fmt.Errorf("encode sample: %w", err)
		}
		budget -= buf.Len()
		if budget < 0 {
			return nil, fmt.Errorf("samples exceed the %d MiB output limit; shorten the interval or reduce fps/dimensions", maxOutputBytes>>20)
		}
		frames = append(frames, sampleFrame{AtMS: times[len(frames)], Width: w, Height: h, JPEG: buf.Bytes()})
	}
	return frames, nil
}

func wave(pcm []byte) []byte {
	// RIFF/WAVE, signed 16-bit mono PCM. Build the final lengths rather than
	// sending a WAV with placeholder lengths from a non-seekable FFmpeg output.
	out := make([]byte, 0, 44+len(pcm))
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(36+len(pcm)))
	out = append(out, "WAVEfmt "...)
	out = binary.LittleEndian.AppendUint32(out, 16)
	out = binary.LittleEndian.AppendUint16(out, 1) // PCM
	out = binary.LittleEndian.AppendUint16(out, 1) // channels
	out = binary.LittleEndian.AppendUint32(out, audioRate)
	out = binary.LittleEndian.AppendUint32(out, audioRate*2)
	out = binary.LittleEndian.AppendUint16(out, 2) // block alignment
	out = binary.LittleEndian.AppendUint16(out, 16)
	out = append(out, "data"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(pcm)))
	return append(out, pcm...)
}
