package localmedia

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const InspectToolName = "inspect_media"

const (
	inspectMediaCallLimit = 12
	inspectMediaWindow    = 10 * time.Minute
)

// InspectTool reads metadata and samples from an approved local media file.
type InspectTool struct {
	approval FileApproval
	mu       sync.Mutex
	calls    []time.Time
}

// FileApproval supplies the host's read policy and error formatting. ApproveFile
// resolves and checks the path without reading its contents, returning its file
// identity as observed before approval.
type FileApproval interface {
	ApproveFile(context.Context, string) (string, os.FileInfo, error)
	ApprovalError(error) core.ToolOutput
}

func NewInspectTool(approval FileApproval) *InspectTool { return &InspectTool{approval: approval} }

func (*InspectTool) CodeModeExposure() core.CodeModeExposure { return InspectCodeModeExposure() }

func InspectCodeModeExposure() core.CodeModeExposure {
	return core.CodeModeExposure{Reason: "ordered_media_output"}
}

type inspectMediaArgs struct {
	Path         string `json:"path"`
	Mode         string `json:"mode"`
	StartMS      *int64 `json:"start_ms"`
	EndMS        *int64 `json:"end_ms"`
	FPS          *int   `json:"fps"`
	MaxWidth     *int   `json:"max_width"`
	MaxHeight    *int   `json:"max_height"`
	IncludeAudio bool   `json:"include_audio"`
}

func (t *InspectTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: InspectToolName, ClientVideo: true,
		Description: "Sampled inspection of an approved local audio/video file or attachment (MP4, WebM, MP3, WAV, Ogg, FLAC, M4A). " +
			"Start with metadata, then read a short, explicit interval, and refine with a shorter interval at higher FPS. " +
			"Samples (JPEGs and optional mono WAV) go to the model; the source stays local. This is not native video or show_media.",
		Schema: map[string]any{
			"type": "object", "required": []string{"path"}, "additionalProperties": false,
			"properties": map[string]any{
				"path":          map[string]any{"type": "string", "description": "Approved local file path, including an attachment's local path. No URLs."},
				"mode":          map[string]any{"type": "string", "enum": []string{"metadata", "read"}, "default": "metadata"},
				"start_ms":      map[string]any{"type": "integer", "minimum": 0, "description": "Inclusive start in milliseconds, required for read."},
				"end_ms":        map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("Exclusive end in milliseconds, required for read. Interval at most %d ms.", maxIntervalMS)},
				"fps":           map[string]any{"type": "integer", "minimum": 0, "maximum": maxFPS, "default": 1, "description": fmt.Sprintf("Sampling rate; 0 skips video. At most %d frames per read.", maxFrames)},
				"max_width":     mediaDimensionSchema(),
				"max_height":    mediaDimensionSchema(),
				"include_audio": map[string]any{"type": "boolean", "default": false, "description": "Include aligned audio, including when reading an audio-only source."},
			},
		},
	}
}

func mediaDimensionSchema() map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "maximum": maxDimension, "default": 480, "description": "Bound the output frame size without enlarging the source."}
}

func (t *InspectTool) Preview(args json.RawMessage) string {
	var a inspectMediaArgs
	if json.Unmarshal(args, &a) != nil {
		return ""
	}
	if a.Mode == "read" {
		return a.Path + " (samples sent to model)"
	}
	return a.Path
}

func (a inspectMediaArgs) request() (*sampleRequest, error) {
	if !IsLocalPath(a.Path) {
		return nil, fmt.Errorf("path must name a local file, not a URL or network share")
	}
	switch a.Mode {
	case "", "metadata":
		if a.StartMS != nil || a.EndMS != nil || a.FPS != nil || a.MaxWidth != nil || a.MaxHeight != nil || a.IncludeAudio {
			return nil, fmt.Errorf("sampling arguments require mode=read")
		}
		return nil, nil
	case "read":
		if a.StartMS == nil || a.EndMS == nil {
			return nil, fmt.Errorf("mode=read requires start_ms and end_ms")
		}
	default:
		return nil, fmt.Errorf("mode must be metadata or read")
	}
	r := &sampleRequest{
		StartMS: *a.StartMS, EndMS: *a.EndMS, Audio: a.IncludeAudio,
		FPS: mediaDefault(a.FPS, 1), MaxWidth: mediaDefault(a.MaxWidth, 480), MaxHeight: mediaDefault(a.MaxHeight, 480),
	}
	return r, r.validate()
}

func mediaDefault(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

func IsLocalPath(path string) bool {
	path = strings.TrimSpace(path)
	volume := filepath.VolumeName(path)
	if path == "" || strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") || strings.Contains(path, "://") {
		return false
	}
	beforeColon, _, colon := strings.Cut(path[len(volume):], ":")
	return !colon || strings.ContainsAny(beforeColon, `/\`)
}

func (t *InspectTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	if id := core.VideoUploadFromContext(ctx); id != "" {
		return t.inspectVideo(ctx, id, args)
	}
	var a inspectMediaArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return inspectMediaError("INVALID_PARAMS", err), nil
	}
	r, err := a.request()
	if err != nil {
		return inspectMediaError("INVALID_PARAMS", err), nil
	}
	if t.approval == nil {
		return inspectMediaError("PERMISSION_DENIED", errors.New("inspect_media requires a read approval manager")), nil
	}
	path, info, err := t.approval.ApproveFile(ctx, a.Path)
	if err != nil {
		if ctx.Err() != nil {
			return core.ToolOutput{}, ctx.Err()
		}
		return t.approval.ApprovalError(err), nil
	}
	out, err := t.inspect(ctx, path, info, r)
	if ctx.Err() != nil {
		return core.ToolOutput{}, ctx.Err()
	}
	if err != nil {
		return inspectMediaError(sampleErrorKind(err), err), nil
	}
	return out, nil
}

func (t *InspectTool) inspect(ctx context.Context, path string, info os.FileInfo, r *sampleRequest) (core.ToolOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectionTimeout)
	defer cancel()
	release, err := acquireDecoder(ctx)
	if err != nil {
		return core.ToolOutput{}, err
	}
	defer release()
	if !t.takeCall(time.Now()) {
		return core.ToolOutput{}, fmt.Errorf("inspect_media is limited to %d calls per %s per tool instance", inspectMediaCallLimit, inspectMediaWindow)
	}
	f, err := openApprovedFile(path, info)
	if err != nil {
		return core.ToolOutput{}, err
	}
	defer f.Close()
	source, err := identifySource(f)
	if err != nil {
		return core.ToolOutput{}, err
	}
	m, err := source.probe(ctx)
	if err != nil {
		return core.ToolOutput{}, err
	}
	metadata := mediaMetadataText(filepath.Base(path), source, m)
	if r == nil {
		return core.TextOutput(metadata), nil
	}
	samples, err := source.readSamples(ctx, m, *r)
	if err != nil {
		return core.ToolOutput{}, err
	}
	return mediaSampleOutput(metadata, m, *r, samples), nil
}

func (t *InspectTool) takeCall(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.calls) > 0 && now.Sub(t.calls[0]) >= inspectMediaWindow {
		t.calls = t.calls[1:]
	}
	if len(t.calls) >= inspectMediaCallLimit {
		return false
	}
	t.calls = append(t.calls, now)
	return true
}

func sampleErrorKind(err error) string {
	switch {
	case errors.Is(err, errRange):
		return "INVALID_PARAMS"
	case errors.Is(err, errUnsupported):
		return "UNSUPPORTED_FORMAT"
	case errors.Is(err, context.DeadlineExceeded):
		return "TIMEOUT"
	default:
		return "EXECUTION_FAILED"
	}
}

func inspectMediaError(kind string, err error) core.ToolOutput {
	return core.ToolOutput{IsError: true, Content: fmt.Sprintf("Error [%s]: %v", kind, err)}
}

func mediaMetadataText(name string, source *sourceFile, m metadata) string {
	duration, video, audio := "unknown or outside supported range", "none", "none"
	if m.DurationMS > 0 {
		duration = fmt.Sprintf("%d ms", m.DurationMS)
	}
	if m.Video != nil {
		video = fmt.Sprintf("%s, %d×%d coded pixels", m.Video.Codec, m.Video.Width, m.Video.Height)
	}
	if m.Audio != nil {
		audio = fmt.Sprintf("%s, %s Hz, %d channel(s)", m.Audio.Codec, m.Audio.SampleRate, m.Audio.Channels)
	}
	return fmt.Sprintf("Sampled inspection of %q (%s, %d bytes).\nDuration: %s\nVideo: %s\nAudio: %s",
		name, source.MIME, source.Size, duration, video, audio)
}

func mediaSampleOutput(metadata string, m metadata, r sampleRequest, samples mediaSamples) core.ToolOutput {
	var out core.ToolOutput
	var text []string
	addText := func(s string) {
		text = append(text, s)
		out.ContentParts = append(out.ContentParts, core.ToolContentPart{Type: core.ToolContentPartText, Text: s})
	}
	addText(fmt.Sprintf("%s\nRequested interval: [%d, %d) ms. Frame labels are sampling times, not exact source presentation timestamps.", metadata, r.StartMS, r.EndMS))
	if len(samples.Frames) == 0 && r.FPS > 0 && m.Video != nil {
		addText("No video frame decoded in the requested interval.")
	}
	for _, frame := range samples.Frames {
		addText(fmt.Sprintf("Frame at %d ms.", frame.AtMS))
		out.ContentParts = append(out.ContentParts, core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/jpeg", Base64: base64.StdEncoding.EncodeToString(frame.JPEG), Width: frame.Width, Height: frame.Height,
		}})
	}
	if r.Audio {
		if len(samples.WAV) > 0 {
			addText(fmt.Sprintf("Audio from %d ms, duration %d ms (24 kHz mono WAV).", r.StartMS, samples.AudioDurationMS))
			out.ContentParts = append(out.ContentParts, core.ToolContentPart{Type: core.ToolContentPartAudioData, AudioData: &core.ToolAudioData{
				MediaType: "audio/wav", Base64: base64.StdEncoding.EncodeToString(samples.WAV), DurationMS: samples.AudioDurationMS, SizeBytes: int64(len(samples.WAV)),
			}})
		} else if m.Audio == nil {
			addText("No audio stream (silent source).")
		} else {
			addText("No audio decoded in the requested interval.")
		}
	} else if m.Video == nil {
		addText("No video stream; use include_audio=true to sample the audio.")
	}
	out.Content = strings.Join(text, "\n")
	return out
}
