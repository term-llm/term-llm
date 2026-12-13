package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// Native reads use the same registered tool, read approval and rate limit as
// sampled inspection. Only the provider can bind a live call to an attachment.
// In particular, no JSON argument can choose a file or supply an upload ID.
func (t *InspectTool) inspectVideo(ctx context.Context, id string, args json.RawMessage) (core.ToolOutput, error) {
	missing := core.ToolOutput{IsError: true, Content: "Video unavailable. Reattach a self-contained MP4 or WebM and check FFmpeg access."}
	var call struct {
		Type string `json:"type"`
		VideoRequest
	}
	if json.Unmarshal(args, &call) != nil || (call.Type != "video_read_call" && call.Type != "video_metadata_call") {
		return missing, nil
	}
	path, err := uploadstore.VideoPath(id)
	if err != nil || t.approval == nil {
		return missing, nil
	}
	path, info, err := t.approval.ApproveFile(ctx, path)
	if ctx.Err() != nil {
		return core.ToolOutput{}, ctx.Err()
	}
	if err != nil {
		return core.ToolOutput{IsError: true, Content: "Video read denied."}, nil
	}
	if !t.takeCall(time.Now()) {
		return core.ToolOutput{IsError: true, Content: "Video read limit reached. Finish with the available samples."}, nil
	}
	f, err := openApprovedFile(path, info)
	if err != nil {
		return missing, nil
	}
	defer f.Close()
	if err := uploadstore.VerifyVideo(ctx, id, f); err != nil {
		return missing, ctx.Err()
	}
	var request *VideoRequest
	if call.Type == "video_read_call" {
		request = &call.VideoRequest
	}
	out, err := ReadVideo(ctx, f, request)
	if ctx.Err() != nil {
		return core.ToolOutput{}, ctx.Err()
	}
	if errors.Is(err, ErrVideoLimit) || errors.Is(err, ErrInvalidVideoRequest) {
		return core.ToolOutput{IsError: true, Content: "Invalid or oversized video read. Try a shorter interval, fewer frames or a smaller size."}, nil
	}
	if err != nil {
		return missing, nil
	}
	return out, nil
}
