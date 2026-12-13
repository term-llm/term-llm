package localmedia

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

const maxSourceMS = 24 * 60 * 60 * 1000

// metadata describes the first video (excluding attached cover art) and audio
// streams. A zero duration means the container did not report a usable duration.
type metadata struct {
	DurationMS int64
	Video      *streamInfo
	Audio      *streamInfo
}

type streamInfo struct {
	Index       int    `json:"index"`
	Kind        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	SampleRate  string `json:"sample_rate"`
	Channels    int    `json:"channels"`
	Disposition struct {
		AttachedPicture int `json:"attached_pic"`
	} `json:"disposition"`
}

func (s *sourceFile) probe(ctx context.Context) (metadata, error) {
	args := append(s.inputOptions(), "-show_entries",
		"format=duration:stream=index,codec_type,codec_name,width,height,sample_rate,channels:stream_disposition=attached_pic",
		"-of", "json", "-i", "fd:")
	out, err := s.run(ctx, "ffprobe", 32<<10, nil, args...)
	if err != nil {
		return metadata{}, err
	}
	var result struct {
		Streams []streamInfo `json:"streams"`
		Format  struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return metadata{}, fmt.Errorf("decode ffprobe metadata: %w", err)
	}
	var m metadata
	if seconds, err := strconv.ParseFloat(result.Format.Duration, 64); err == nil && seconds > 0 && seconds <= maxSourceMS/1000 {
		m.DurationMS = int64(math.Ceil(seconds * 1000))
	}
	for i := range result.Streams {
		stream := &result.Streams[i]
		switch stream.Kind {
		case "video":
			if m.Video == nil && stream.Disposition.AttachedPicture == 0 {
				m.Video = stream
			}
		case "audio":
			if m.Audio == nil {
				m.Audio = stream
			}
		}
	}
	if m.Video == nil && m.Audio == nil {
		return metadata{}, fmt.Errorf("media contains no video or audio stream")
	}
	return m, nil
}
