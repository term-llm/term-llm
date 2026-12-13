package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	maxVideoSeconds      = 30
	minVideoFPS          = 0.001
	maxVideoFPS          = 24
	maxVideoFrames       = 48
	maxVideoDimension    = 2048
	maxVideoFramePixels  = 2 << 20
	maxVideoOutputBytes  = 8 << 20        // JPEG and WAV bytes before base64
	minVideoAudioSamples = audioRate / 80 // 12.5 ms
)

var (
	// ErrInvalidVideoRequest identifies invalid time, modality or frame options.
	ErrInvalidVideoRequest = errors.New("invalid video read request")
	// ErrVideoLimit identifies requests exceeding this client's resource limits.
	ErrVideoLimit = errors.New("local video read limit exceeded")
	// ErrVideoUnavailable identifies media or decoders unable to fulfill a read.
	ErrVideoUnavailable = errors.New("local video read unavailable")
)

// VideoRequest contains the decoder options of a Responses API video_read_call.
// A missing start_seconds means zero; end_seconds and modalities are required.
type VideoRequest struct {
	StartSeconds float64            `json:"start_seconds"`
	EndSeconds   float64            `json:"end_seconds"`
	Modalities   []string           `json:"modalities"`
	Frames       *VideoFrameOptions `json:"frames"`
}

// VideoFrameOptions specifies a sampling rate, optional display-pixel crop, and
// optional exact output size. The crop is applied before resizing.
type VideoFrameOptions struct {
	FPS  float64    `json:"fps"`
	Crop *VideoCrop `json:"crop"`
	Size *VideoSize `json:"size"`
}

// VideoCrop is a rectangle measured from the top left in source display pixels.
type VideoCrop struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// VideoSize specifies the exact output dimensions in pixels.
type VideoSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type videoMetadata struct {
	DurationSeconds float64 `json:"duration_seconds"`
	Width           int     `json:"width"`
	Height          int     `json:"height"`
	SourceFPS       float64 `json:"source_fps"`
	HasAudio        bool    `json:"has_audio"`
}

// ReadVideo returns a client video read as timestamped media parts, or, for a
// nil request, the JSON metadata object as text. The caller must supply an already
// approved open file, retain ownership, and not use it concurrently with this
// call. ReadVideo does not open its path and restores its seek position.
// Errors may contain local diagnostics; do not send them directly to a model.
func ReadVideo(ctx context.Context, f *os.File, request *VideoRequest) (core.ToolOutput, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	if request != nil {
		if err := request.validate(); err != nil {
			return core.ToolOutput{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, inspectionTimeout)
	defer cancel()
	release, err := acquireDecoder(ctx)
	if err != nil {
		return core.ToolOutput{}, videoDecoderError(err)
	}
	defer release()
	if f == nil {
		return core.ToolOutput{}, fmt.Errorf("%w: no open video", ErrVideoUnavailable)
	}
	source, err := identifySource(f)
	if err != nil {
		return core.ToolOutput{}, videoDecoderError(err)
	}
	if source.MIME != "video/mp4" && source.MIME != "video/webm" {
		return core.ToolOutput{}, fmt.Errorf("%w: expected self-contained MP4 or WebM video", ErrVideoUnavailable)
	}
	position, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return core.ToolOutput{}, videoDecoderError(err)
	}
	defer f.Seek(position, io.SeekStart) // caller owns the descriptor

	probe, err := source.probeVideo(ctx)
	if err != nil {
		return core.ToolOutput{}, videoDecoderError(err)
	}
	if request == nil {
		data, err := json.Marshal(probe.videoMetadata)
		if err != nil {
			return core.ToolOutput{}, videoDecoderError(err)
		}
		return core.TextOutput(string(data)), nil
	}
	out, err := source.readVideo(ctx, probe, request)
	if err != nil {
		return core.ToolOutput{}, videoDecoderError(err)
	}
	return out, nil
}

func videoDecoderError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrInvalidVideoRequest), errors.Is(err, ErrVideoLimit), errors.Is(err, ErrVideoUnavailable):
		return err
	case errors.Is(err, errDecoderOutputLimit):
		return fmt.Errorf("%w: JPEG and WAV data exceed %d MiB", ErrVideoLimit, maxVideoOutputBytes>>20)
	default:
		return fmt.Errorf("%w: %w", ErrVideoUnavailable, err)
	}
}

func (r *VideoRequest) validate() error {
	if !finite(r.StartSeconds) || !finite(r.EndSeconds) || r.StartSeconds < 0 || r.EndSeconds <= r.StartSeconds {
		return fmt.Errorf("%w: require 0 <= start_seconds < end_seconds", ErrInvalidVideoRequest)
	}
	if r.EndSeconds > maxSourceMS/1000 {
		return fmt.Errorf("%w: timestamps must not exceed 24 hours", ErrVideoLimit)
	}
	frames, audio := false, false
	for _, modality := range r.Modalities {
		switch {
		case modality == "frames" && !frames:
			frames = true
		case modality == "audio" && !audio:
			audio = true
		default:
			return fmt.Errorf("%w: modalities must be unique and contain only frames or audio", ErrInvalidVideoRequest)
		}
	}
	if !frames && !audio {
		return fmt.Errorf("%w: request frames, audio, or both", ErrInvalidVideoRequest)
	}
	if frames {
		return r.Frames.validate()
	}
	return nil
}

func (f *VideoFrameOptions) validate() error {
	if f == nil || !finite(f.FPS) || f.FPS <= 0 {
		return fmt.Errorf("%w: frames.fps must be positive", ErrInvalidVideoRequest)
	}
	if f.FPS < minVideoFPS || f.FPS > maxVideoFPS {
		return fmt.Errorf("%w: frames.fps must be between %g and %d", ErrVideoLimit, minVideoFPS, maxVideoFPS)
	}
	if c := f.Crop; c != nil && (c.X < 0 || c.Y < 0 || c.Width <= 0 || c.Height <= 0) {
		return fmt.Errorf("%w: invalid frame crop rectangle", ErrInvalidVideoRequest)
	}
	if s := f.Size; s != nil {
		return validateVideoSize(s.Width, s.Height)
	}
	return nil
}

func validateVideoSize(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("%w: frame dimensions must be positive", ErrInvalidVideoRequest)
	}
	if w > maxVideoDimension || h > maxVideoDimension || w*h > maxVideoFramePixels {
		return fmt.Errorf("%w: frame size may have at most %d pixels per side and %d total pixels; request a smaller size", ErrVideoLimit, maxVideoDimension, maxVideoFramePixels)
	}
	return nil
}

func finite(value float64) bool { return !math.IsInf(value, 0) && !math.IsNaN(value) }
