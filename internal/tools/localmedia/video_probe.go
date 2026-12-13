package localmedia

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type videoProbe struct {
	videoMetadata
	videoIndex int
	audioIndex int
}

type videoProbeStream struct {
	streamInfo
	Duration string `json:"duration"`
	AvgFPS   string `json:"avg_frame_rate"`
	NomFPS   string `json:"r_frame_rate"`
	SAR      string `json:"sample_aspect_ratio"`
	SideData []struct {
		Rotation *float64 `json:"rotation"`
	} `json:"side_data_list"`
}

func (s *sourceFile) probeVideo(ctx context.Context) (videoProbe, error) {
	args := append(s.inputOptions(), "-show_entries",
		"format=duration,start_time:stream=index,codec_type,width,height,duration,avg_frame_rate,r_frame_rate,sample_aspect_ratio:stream_disposition=attached_pic:stream_side_data=rotation",
		"-of", "json", "-i", "fd:")
	data, err := s.run(ctx, "ffprobe", 32<<10, nil, args...)
	if err != nil {
		return videoProbe{}, err
	}
	var result struct {
		Streams []videoProbeStream `json:"streams"`
		Format  struct {
			Duration  string `json:"duration"`
			StartTime string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return videoProbe{}, fmt.Errorf("decode video metadata: %w", err)
	}
	var video *videoProbeStream
	probe := videoProbe{audioIndex: -1}
	for i := range result.Streams {
		stream := &result.Streams[i]
		switch {
		case stream.Kind == "video" && stream.Disposition.AttachedPicture == 0 && video == nil:
			video = stream
		case stream.Kind == "audio" && probe.audioIndex < 0:
			probe.audioIndex = stream.Index
		}
	}
	if video == nil {
		return videoProbe{}, fmt.Errorf("%w: no video stream", ErrVideoUnavailable)
	}
	probe.videoIndex = video.Index
	probe.HasAudio = probe.audioIndex >= 0
	probe.Width, probe.Height, err = video.displaySize()
	if err != nil {
		return videoProbe{}, err
	}
	probe.SourceFPS = videoRatio(video.AvgFPS, "/")
	if probe.SourceFPS == 0 {
		probe.SourceFPS = videoRatio(video.NomFPS, "/")
	}
	if probe.SourceFPS == 0 {
		return videoProbe{}, fmt.Errorf("%w: unknown source frame rate", ErrVideoUnavailable)
	}
	if probe.DurationSeconds, _ = strconv.ParseFloat(result.Format.Duration, 64); probe.DurationSeconds == 0 {
		probe.DurationSeconds, _ = strconv.ParseFloat(video.Duration, 64)
	} else if s.format == "matroska" {
		// FFmpeg reports the Matroska segment endpoint as format.duration.
		// Remove a positive timestamp origin, as the reader seeks relative to
		// the start. Negative codec preroll should not extend the duration.
		if start, err := strconv.ParseFloat(result.Format.StartTime, 64); err == nil && finite(start) && start > 0 {
			probe.DurationSeconds = math.Round((probe.DurationSeconds-start)*videoTimeScale) / videoTimeScale
		}
	}
	if !finite(probe.DurationSeconds) || probe.DurationSeconds <= 0 {
		return videoProbe{}, fmt.Errorf("%w: unknown source duration", ErrVideoUnavailable)
	}
	if probe.DurationSeconds > maxSourceMS/1000 {
		return videoProbe{}, fmt.Errorf("%w: source duration exceeds 24 hours", ErrVideoLimit)
	}
	return probe, nil
}

func (v *videoProbeStream) displaySize() (int, int, error) {
	const maxEdge, maxArea = 8192, 1 << 24 // bounded before filters, as well as at decode
	w, h := v.Width, v.Height
	if w <= 0 || h <= 0 || w > maxEdge || h > maxEdge || w*h > maxArea {
		return 0, 0, fmt.Errorf("%w: unsupported source frame dimensions", ErrVideoLimit)
	}
	if sar := videoRatio(v.SAR, ":"); sar > 0 {
		displayWidth := math.Round(float64(w) * sar)
		if displayWidth < 1 || displayWidth > maxEdge || displayWidth*float64(h) > maxArea {
			return 0, 0, fmt.Errorf("%w: unsupported source display dimensions", ErrVideoLimit)
		}
		w = int(displayWidth)
	}
	for _, side := range v.SideData {
		if side.Rotation == nil {
			continue
		}
		turns := math.Round(*side.Rotation / 90)
		if math.Abs(*side.Rotation-turns*90) > 0.01 {
			return 0, 0, fmt.Errorf("%w: source rotation is not a multiple of 90 degrees", ErrVideoUnavailable)
		}
		if math.Mod(turns, 2) != 0 {
			w, h = h, w
		}
		break
	}
	return w, h, nil
}

func videoRatio(s, separator string) float64 {
	num, den, _ := strings.Cut(s, separator)
	n, errN := strconv.ParseInt(num, 10, 32)
	d, errD := strconv.ParseInt(den, 10, 32)
	if errN != nil || errD != nil || n <= 0 || d <= 0 {
		return 0
	}
	return float64(n) / float64(d)
}
