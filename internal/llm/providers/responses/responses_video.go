package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// Client video is a tool protocol, not a document upload. The model sees an
// opaque per-attachment handle, never the upload capability or local path.
// https://developers.openai.com/api/docs/guides/tools-video-understanding
const (
	videoReadCall     = "video_read_call"
	videoMetadataCall = "video_metadata_call"
	videoReader       = "inspect_media"
)

func videoOutputType(t string) bool {
	return t == videoReadCall+"_output" || t == videoMetadataCall+"_output"
}

type clientVideo struct {
	disabled bool
	uploads  map[string]string // opaque video_id -> approved local upload ID
	calls    map[string]string // call_id -> native output type on continuation/replay
}

func videoID(upload string) string {
	h := sha256.Sum256([]byte(upload))
	return "vid_" + hex.EncodeToString(h[:16])
}

func videoUpload(part Part) string {
	f := part.FileData
	if part.Type != PartFile || f == nil || (f.MediaType != "video/mp4" && f.MediaType != "video/webm") || !uploadstore.IsReferenceID(f.UploadID) {
		return ""
	}
	return f.UploadID
}

// EnableClientVideo is called only on the public Astra route. A user file is
// necessary but not sufficient: the actual built-in reader must be enabled.
func (r *ResponsesRequest) EnableClientVideo(tools []ToolSpec) {
	if !slices.ContainsFunc(tools, func(s ToolSpec) bool { return s.ClientVideo && s.Name == videoReader }) {
		return
	}
	var v *clientVideo
	for _, m := range r.Messages {
		if m.Role != RoleUser && m.Role != RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if m.Role == RoleUser {
				if upload := videoUpload(p); upload != "" {
					if v == nil {
						v = &clientVideo{uploads: make(map[string]string), calls: make(map[string]string)}
					}
					v.uploads[videoID(upload)] = upload
				}
			} else if v != nil && p.ProviderReplay != nil {
				if c, ok := parseVideoCall(p.ProviderReplay.Raw); ok && v.uploads[c.VideoID] != "" {
					v.calls[c.CallID] = c.Type + "_output"
				}
			}
		}
	}
	if v == nil || (r.ToolChoice == "none" && len(v.calls) == 0) {
		return
	}
	// A final tool_choice:none still owes results for preceding reads.
	v.disabled = r.ToolChoice == "none"
	r.video = v
	r.Tools = append(r.Tools, map[string]any{"type": "video_read", "execution": "client"})
}

type videoCall struct {
	Type      string  `json:"type"`
	CallID    string  `json:"call_id"`
	Execution *string `json:"execution"`
	VideoID   string  `json:"video_id"`
	FileID    *string `json:"file_id"`
	Status    string  `json:"status"`
}

func parseVideoCall(raw json.RawMessage) (c videoCall, ok bool) {
	if !bytes.Contains(raw, []byte(`"video_`)) || json.Unmarshal(raw, &c) != nil {
		return c, false
	}
	if c.FileID != nil || c.VideoID == "" || strings.TrimSpace(c.CallID) == "" || (c.Status != "" && c.Status != "completed") {
		return c, false
	}
	if c.Execution == nil {
		return c, c.Type == videoReadCall
	}
	return c, (c.Type == videoReadCall || c.Type == videoMetadataCall) && *c.Execution == "client"
}

// Dispatch through normal engine turns: no hidden provider loop, extra
// allowance, or model-controlled path. Keep the original replay (including
// compression) separate from the non-serializable local execution grant.
func (h *responsesStreamEventHandler) bindVideoCall(index int, raw json.RawMessage) (json.RawMessage, error) {
	c, ok := parseVideoCall(raw)
	if !ok || h.ordered == nil || h.ordered.video == nil || h.ordered.video.disabled || h.toolState.calls[index] != nil {
		return nil, errors.New("invalid or unexpected client video call")
	}
	if h.ordered.video.calls[c.CallID] != "" {
		return nil, errors.New("repeated client video call ID")
	}
	upload := h.ordered.video.uploads[c.VideoID]
	if upload == "" {
		return nil, errors.New("video call does not reference an attached video")
	}
	// OpenAI can omit execution on a client read, but requires it on replay.
	// Preserve compression and unknown fields without converting numbers.
	if c.Execution == nil {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		fields["execution"] = json.RawMessage(`"client"`)
		var err error
		raw, err = json.Marshal(fields)
		if err != nil {
			return nil, err
		}
	}
	h.toolState.FinishCall(index, c.CallID, "", videoReader, string(raw))
	h.toolState.calls[index].videoUploadID = upload
	return raw, nil
}

type videoFrame struct {
	Timestamp float64 `json:"timestamp_seconds"`
	ImageURL  string  `json:"image_url"`
}

type videoAudio struct {
	Start    float64 `json:"start_seconds"`
	AudioURL string  `json:"audio_url"`
}

type videoSegment struct {
	Frames []videoFrame `json:"frames,omitempty"`
	Audio  *videoAudio  `json:"audio,omitempty"`
}

func videoResultItem(typ string, result *core.ToolResult) ResponsesInputItem {
	wire := struct {
		Type      string `json:"type"`
		Execution string `json:"execution"`
		CallID    string `json:"call_id"`
		Status    string `json:"status,omitempty"`
		Output    any    `json:"output"`
	}{Type: typ, Execution: "client", CallID: result.ID, Output: videoResult(typ, result)}
	if typ == videoReadCall+"_output" {
		wire.Status = "completed"
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		wire.Output = "Video data could not be encoded."
		raw, _ = json.Marshal(wire)
	}
	return ResponsesInputItem{Type: typ, CallID: result.ID, Raw: raw}
}

func videoResult(typ string, r *core.ToolResult) any {
	const unavailable = "Video unavailable. Check read permission or try a shorter interval with fewer, smaller frames."
	if r.IsError || r.Name != videoReader {
		return unavailable
	}
	if typ == videoMetadataCall+"_output" {
		var metadata struct {
			Duration float64 `json:"duration_seconds"`
			Width    int     `json:"width"`
			Height   int     `json:"height"`
			FPS      float64 `json:"source_fps"`
			HasAudio bool    `json:"has_audio"`
		}
		if json.Unmarshal([]byte(r.Content), &metadata) != nil || metadata.Duration <= 0 || metadata.Width <= 0 || metadata.Height <= 0 || metadata.FPS <= 0 {
			return unavailable
		}
		return metadata
	}
	var out videoSegment
	for _, part := range r.ContentParts {
		ts := part.TimestampSeconds
		if ts < 0 {
			return unavailable
		}
		switch part.Type {
		case core.ToolContentPartImageData:
			image := part.ImageData
			if image == nil || image.MediaType != "image/jpeg" || image.Base64 == "" || (len(out.Frames) > 0 && ts <= out.Frames[len(out.Frames)-1].Timestamp) {
				return unavailable
			}
			out.Frames = append(out.Frames, videoFrame{ts, "data:image/jpeg;base64," + image.Base64})
		case core.ToolContentPartAudioData:
			if out.Audio != nil || part.AudioData == nil || part.AudioData.Base64 == "" {
				return unavailable
			}
			out.Audio = &videoAudio{ts, responsesAudioURL(part.AudioData.Base64)}
		default:
			return unavailable // e.g. an omitted historical soundtrack
		}
	}
	if len(out.Frames) == 0 && out.Audio == nil {
		return unavailable
	}
	return out
}

// Compaction can remove the attachment while retaining the read. A route or
// tool change can also remove access. Don't replay an orphan call, forward
// its samples as an unrelated user image, or continue stale server state.
func (r *ResponsesRequest) stripUnsupportedVideo() {
	var omit map[string]bool
	for _, m := range r.Messages {
		if m.Role != RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if p.ProviderReplay == nil {
				continue
			}
			if c, ok := parseVideoCall(p.ProviderReplay.Raw); ok && (r.video == nil || r.video.calls[c.CallID] == "") {
				if omit == nil {
					omit = make(map[string]bool)
				}
				omit[c.CallID] = true
			}
		}
	}
	if len(omit) == 0 {
		return
	}
	r.omittedVideo = true
	r.Input = nil
	r.Messages = slices.Clone(r.Messages)
	for i, m := range r.Messages {
		if m.Role != RoleAssistant && m.Role != RoleTool {
			continue
		}
		parts := slices.DeleteFunc(slices.Clone(m.Parts), func(p Part) bool {
			if p.ProviderReplay != nil {
				c, ok := parseVideoCall(p.ProviderReplay.Raw)
				return ok && omit[c.CallID]
			}
			return (p.ToolCall != nil && omit[p.ToolCall.ID]) || (p.ToolResult != nil && omit[p.ToolResult.ID])
		})
		r.Messages[i].Parts = parts
	}
}

// The inline limit includes the prefixes, replays, ordinary images and audio.
// Check before allocating the data URLs, even on a warm continuation: it may
// need to fall back to stateless replay. Audio was normalized in preflight.
func videoMediaFits(messages []Message, remaining int64) bool {
	charge := func(mt, data string) {
		if data != "" {
			remaining -= int64(len("data:;base64,") + len(mt) + len(data))
		}
	}
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.ImageData != nil {
				charge(p.ImageData.MediaType, p.ImageData.Base64)
			}
			if core.IsAudioFilePart(p) {
				charge(core.WAVMediaType, p.FileData.Base64)
			}
			if p.ToolResult == nil {
				continue
			}
			for _, item := range p.ToolResult.ContentParts {
				if image := item.ImageData; image != nil {
					charge(image.MediaType, image.Base64)
				}
				if audio := item.AudioData; audio != nil {
					charge(core.WAVMediaType, audio.Base64)
				}
			}
		}
	}
	return remaining > 0
}
