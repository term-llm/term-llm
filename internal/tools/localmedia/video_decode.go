package localmedia

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/procutil"
)

const videoTimeScale = 1e6 // FFmpeg's seek and trim precision (microseconds).

type videoInterval struct{ start, end float64 }

func (i videoInterval) at(tick int, fps float64) float64 { return i.start + float64(tick)/fps }

func (i videoInterval) count(fps float64) (int, error) {
	// Compare the grid to the exclusive end directly. Allow one ULP at the
	// boundary for rounding of decimal inputs and non-integer sampling rates.
	for n := 1; n <= maxVideoFrames; n++ {
		if math.Nextafter(i.at(n, fps), math.Inf(1)) >= i.end {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%w: request at most %d frames per read", ErrVideoLimit, maxVideoFrames)
}

func (s *sourceFile) readVideo(ctx context.Context, p videoProbe, r *VideoRequest) (core.ToolOutput, error) {
	i := videoInterval{start: r.StartSeconds, end: min(r.EndSeconds, p.DurationSeconds)}
	span := videoMicros(i.end) - videoMicros(i.start)
	if span <= 0 {
		return core.ToolOutput{}, fmt.Errorf("%w: no readable interval before the end of the video", ErrInvalidVideoRequest)
	}
	if span > maxVideoSeconds*videoTimeScale {
		return core.ToolOutput{}, fmt.Errorf("%w: request at most %d seconds per read", ErrVideoLimit, maxVideoSeconds)
	}
	wantFrames, wantAudio := slices.Contains(r.Modalities, "frames"), slices.Contains(r.Modalities, "audio")
	if wantAudio && !wantFrames && !p.HasAudio {
		return core.ToolOutput{}, fmt.Errorf("%w: video has no audio stream", ErrVideoUnavailable)
	}
	audioSamples := 0
	budget := maxVideoOutputBytes
	if wantAudio && p.HasAudio {
		audioSamples = int(span * audioRate / videoTimeScale)
		if audioSamples < minVideoAudioSamples {
			return core.ToolOutput{}, fmt.Errorf("%w: audio needs at least 12.5 milliseconds", ErrVideoLimit)
		}
		budget -= 44 + 2*audioSamples // exact WAV header plus signed 16-bit PCM
	}
	var out core.ToolOutput
	if wantFrames {
		frames, err := s.readVideoFrames(ctx, p, i, r.Frames, budget)
		if err != nil {
			return core.ToolOutput{}, err
		}
		out.ContentParts = frames
	}
	summary := fmt.Sprintf("Video read [%.6g, %.6g) seconds: %d JPEG frame(s)", i.start, i.end, len(out.ContentParts))
	if audioSamples > 0 {
		audio, err := s.readVideoAudio(ctx, p.audioIndex, i, audioSamples)
		if err != nil {
			return core.ToolOutput{}, err
		}
		out.ContentParts = append(out.ContentParts, audio)
		summary += " and aligned WAV audio"
	} else if wantAudio {
		summary += " (no audio stream)"
	}
	out.Content = summary + "."
	return out, nil
}

func videoMicros(at float64) int64 { return int64(math.Round(at * videoTimeScale)) }

func videoSeconds(us int64) string {
	return fmt.Sprintf("%d.%06d", us/videoTimeScale, us%videoTimeScale)
}

func (s *sourceFile) videoInput(seek int64, streamIndex int, keepPTS bool) []string {
	args := []string{"-nostdin", "-xerror", "-filter_threads", "1"}
	if keepPTS {
		// Seek to the preceding keyframe without discarding the last frame
		// visible at the requested start (which need not fall on a frame PTS).
		args = append(args, "-copyts", "-start_at_zero", "-noaccurate_seek")
	}
	args = append(args, s.inputOptions()...)
	return append(args, "-ss", videoSeconds(seek), "-i", "fd:",
		"-map", "0:"+strconv.Itoa(streamIndex), "-map_metadata", "-1", "-threads", "1", "-sn", "-dn")
}

func (s *sourceFile) readVideoAudio(ctx context.Context, index int, i videoInterval, samples int) (core.ToolContentPart, error) {
	start, end := videoMicros(i.start), videoMicros(i.end)
	filter := fmt.Sprintf("atrim=end=%s,aresample=%d:async=1:first_pts=0,atrim=end_sample=%d", videoSeconds(end-start), audioRate, samples)
	args := append(s.videoInput(start, index, false), "-vn", "-af", filter,
		"-ac", "1", "-ar", strconv.Itoa(audioRate), "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	pcm, err := s.run(ctx, "ffmpeg", 2*samples, nil, args...)
	if err != nil {
		return core.ToolContentPart{}, err
	}
	// Pad the trailing gap if the audio stream ends before the video, including
	// a read that falls entirely after the last audio packet.
	decoded := len(pcm)
	pcm = slices.Grow(pcm, 2*samples-decoded)[:2*samples]
	clear(pcm[decoded:])
	wav := wave(pcm)
	return core.ToolContentPart{
		Type: core.ToolContentPartAudioData, TimestampSeconds: i.start,
		AudioData: &core.ToolAudioData{
			MediaType: "audio/wav", Base64: base64.StdEncoding.EncodeToString(wav),
			DurationMS: int64((len(pcm) + audioBytesMS - 1) / audioBytesMS), SizeBytes: int64(len(wav)),
		},
	}, nil
}

func videoFrameFilters(p videoProbe, i videoInterval, f *VideoFrameOptions, n int) (string, VideoSize, error) {
	// FFmpeg's autorotation precedes these filters. Normalize non-square
	// pixels to the probed display dimensions before applying an exact crop.
	filter := fmt.Sprintf("settb=AVTB,trim=end=%s,setpts=PTS-%d,fps=%s:round=up:eof_action=pass,trim=start_pts=0:end_pts=%d,scale=%d:%d,setsar=1",
		videoSeconds(videoMicros(i.end)), videoMicros(i.start), strconv.FormatFloat(f.FPS, 'f', -1, 64), n, p.Width, p.Height)
	size := VideoSize{Width: p.Width, Height: p.Height}
	if c := f.Crop; c != nil {
		if c.Width > size.Width || c.Height > size.Height || c.X > size.Width-c.Width || c.Y > size.Height-c.Height {
			return "", VideoSize{}, fmt.Errorf("%w: frame crop must fit within the %dx%d source display", ErrInvalidVideoRequest, size.Width, size.Height)
		}
		filter += fmt.Sprintf(",format=yuv444p,crop=%d:%d:%d:%d:exact=1", c.Width, c.Height, c.X, c.Y)
		size = VideoSize{Width: c.Width, Height: c.Height}
	}
	if f.Size != nil {
		size = *f.Size
		filter += fmt.Sprintf(",scale=%d:%d,setsar=1", size.Width, size.Height)
	}
	return filter, size, validateVideoSize(size.Width, size.Height)
}

func (s *sourceFile) readVideoFrames(ctx context.Context, p videoProbe, i videoInterval, f *VideoFrameOptions, budget int) ([]core.ToolContentPart, error) {
	n, err := i.count(f.FPS)
	if err != nil {
		return nil, err
	}
	filter, size, err := videoFrameFilters(p, i, f, n)
	if err != nil {
		return nil, err
	}
	args := append(s.videoInput(videoMicros(i.start), p.videoIndex, true), "-an", "-vf", filter,
		"-frames:v", strconv.Itoa(n), "-fps_mode", "passthrough", "-enc_time_base", "filter",
		"-c:v", "mjpeg", "-q:v", "4", "-pix_fmt", "yuvj444p",
		"-f", "tee", "[f=image2pipe]pipe:1|[f=framecrc]pipe:2")
	trace := procutil.NewLimitedBuffer(8192)
	jpeg, err := s.run(ctx, "ffmpeg", budget, trace, args...)
	if err != nil {
		return nil, err
	}
	if len(jpeg) == 0 {
		return nil, fmt.Errorf("%w: no video frame found in the requested interval", ErrVideoUnavailable)
	}
	if trace.Truncated() {
		return nil, fmt.Errorf("%w: frame timing exceeded the output limit", ErrVideoLimit)
	}
	return unpackVideoFrames(jpeg, trace.String(), i, f.FPS, n, size)
}

func unpackVideoFrames(jpegs []byte, trace string, i videoInterval, fps float64, n int, size VideoSize) ([]core.ToolContentPart, error) {
	frames := make([]core.ToolContentPart, 0, n)
	last := -1
	var timeBaseOK bool
	for _, line := range strings.Split(strings.TrimSpace(trace), "\n") {
		if value, ok := strings.CutPrefix(line, "#tb 0: "); ok {
			timeBaseOK = math.Abs(videoRatio(value, "/")*fps-1) < 1e-6
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",") // stream, DTS, PTS, duration, packet size, CRC
		if !timeBaseOK || len(fields) < 6 || strings.TrimSpace(fields[0]) != "0" {
			return nil, fmt.Errorf("invalid JPEG timing from ffmpeg")
		}
		pts, ptsErr := strconv.Atoi(strings.TrimSpace(fields[2]))
		length, sizeErr := strconv.Atoi(strings.TrimSpace(fields[4]))
		if ptsErr != nil || sizeErr != nil || pts <= last || pts >= n || length <= 0 || length > len(jpegs) {
			return nil, fmt.Errorf("invalid JPEG packet bounds from ffmpeg")
		}
		frames = append(frames, core.ToolContentPart{
			Type: core.ToolContentPartImageData, TimestampSeconds: i.at(pts, fps),
			ImageData: &core.ToolImageData{MediaType: "image/jpeg", Width: size.Width, Height: size.Height,
				Base64: base64.StdEncoding.EncodeToString(jpegs[:length])},
		})
		last, jpegs = pts, jpegs[length:]
	}
	if len(jpegs) != 0 {
		return nil, fmt.Errorf("JPEG output does not match timing records from ffmpeg")
	}
	return frames, nil
}
