package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mediatype"
	"github.com/term-llm/term-llm/internal/tools/localmedia"
)

// MediaPublisher imports approved local media into storage owned by a
// presentation surface. Serve runtimes use this to make media durable and safe
// to publish without granting the HTTP layer arbitrary filesystem access.
type MediaPublisher interface {
	PublishMedia(ctx context.Context, sourcePath, mediaType string) (string, error)
}

// ShowMediaTool presents an existing local image, video, audio, or text file to the user.
type ShowMediaTool struct {
	approval    *ApprovalManager
	config      *ToolConfig
	publisherMu sync.RWMutex
	publisher   MediaPublisher
}

func NewShowMediaTool(approval *ApprovalManager, configs ...*ToolConfig) *ShowMediaTool {
	return &ShowMediaTool{approval: approval, config: optionalToolConfig(configs)}
}

func (t *ShowMediaTool) SetPublisher(publisher MediaPublisher) {
	t.publisherMu.Lock()
	defer t.publisherMu.Unlock()
	t.publisher = publisher
}

func (t *ShowMediaTool) mediaPublisher() MediaPublisher {
	t.publisherMu.RLock()
	defer t.publisherMu.RUnlock()
	return t.publisher
}

type ShowMediaArgs struct {
	Path    string `json:"path"`
	Caption string `json:"caption,omitempty"`
}

func (t *ShowMediaTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: ShowMediaToolName,
		Description: "Register an existing image, video, audio, or text file so it can be placed in your response. The result returns an opaque " +
			"term-llm-media URL; embed that exact URL on its own line with Markdown image syntax and choose context-appropriate alt text. " +
			"Use this when the user should see, hear, or interact with the artifact, not merely when you need to inspect it. For HTML previews, keep assets and scripts in the same file; external subresources and API requests are blocked. " +
			"Supports PNG, JPEG, GIF, WebP, BMP, MP4, WebM, MP3, WAV, Ogg Opus/Vorbis, FLAC, M4A, and audio-only WebM; images up to 25 MiB, videos up to 256 MiB, audio up to 100 MiB, and UTF-8 text up to 4 MiB. .html/.htm create interactive previews, .md/.markdown are Markdown, and other text is shown raw.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path to an existing image, video, audio, or text file to show to the user",
				},
				"caption": map[string]any{
					"type":        "string",
					"description": "Optional short caption shown with the media",
				},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
	}
}

func (t *ShowMediaTool) Preview(args json.RawMessage) string {
	var a ShowMediaArgs
	if json.Unmarshal(args, &a) != nil {
		return ""
	}
	return a.Path
}

func (t *ShowMediaTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var a ShowMediaArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return toolErrorOutput("", NewToolError(ErrInvalidParams, err.Error())), nil
	}
	if strings.TrimSpace(a.Path) == "" {
		return toolErrorOutput("", NewToolError(ErrInvalidParams, "path is required")), nil
	}
	resolved, err := resolveToolPathWithConfig(a.Path, false, t.config)
	if err != nil {
		if toolErr, ok := err.(*ToolError); ok {
			return toolErrorOutput("", toolErr), nil
		}
		return toolErrorOutput("", NewToolErrorf(ErrInvalidParams, "cannot resolve path: %v", err)), nil
	}
	if t.approval != nil {
		outcome, approvalErr := t.approval.CheckPathApprovalWithContext(ctx, ShowMediaToolName, resolved, a.Path, false)
		if approvalErr != nil {
			return pathApprovalErrorOutput("", approvalErr), nil
		}
		if outcome == Cancel {
			return pathApprovalErrorOutput("", NewToolErrorf(ErrPermissionDenied, "access denied: %s", a.Path)), nil
		}
	}

	f, err := os.Open(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return toolErrorOutput("", NewToolError(ErrFileNotFound, a.Path)), nil
		}
		return toolErrorOutput("", NewToolErrorf(ErrExecutionFailed, "cannot open file: %v", err)), nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return toolErrorOutput("", NewToolErrorf(ErrExecutionFailed, "cannot stat file: %v", err)), nil
	}
	if !info.Mode().IsRegular() {
		return toolErrorOutput("", NewToolError(ErrInvalidParams, "path must be a regular file")), nil
	}

	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	format, inspectErr := localmedia.InspectPresentation(f, info.Size(), resolved)
	if inspectErr != nil {
		if errors.Is(inspectErr, mediatype.ErrUnsupported) {
			return toolErrorOutput("", NewToolError(ErrUnsupportedFormat,
				"unsupported media format (supported: PNG, JPEG, GIF, WebP, BMP, MP4, WebM, MP3, WAV, Ogg Opus/Vorbis, FLAC, M4A, audio-only WebM, UTF-8 text)")), nil
		}
		return toolErrorOutput("", NewToolErrorf(ErrExecutionFailed, "cannot inspect file: %v", inspectErr)), nil
	}
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	mediaType := format.MIME
	if info.Size() > format.MaxBytes {
		return toolErrorOutput("", NewToolErrorf(ErrInvalidParams,
			"%s is %.1f MiB; show_media supports %s files up to %d MiB", filepath.Base(a.Path), float64(info.Size())/(1<<20), format.Kind, format.MaxBytes>>20)), nil
	}

	reference, err := localmedia.NewPresentationReference()
	if err != nil {
		return toolErrorOutput("", NewToolErrorf(ErrExecutionFailed, "cannot create media reference: %v", err)), nil
	}
	storedPath := ""
	if publisher := t.mediaPublisher(); publisher != nil {
		storedPath, err = publisher.PublishMedia(ctx, resolved, mediaType)
		if err != nil {
			return toolErrorOutput("", NewToolErrorf(ErrExecutionFailed, "cannot publish media: %v", err)), nil
		}
		if strings.TrimSpace(storedPath) == "" {
			return toolErrorOutput("", NewToolError(ErrExecutionFailed, "media publisher returned no stored path")), nil
		}
	}

	return localmedia.PresentationOutput(reference, mediaType, a.Path, resolved, storedPath, a.Caption), nil
}
