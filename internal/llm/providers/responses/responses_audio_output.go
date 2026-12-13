package responses

import (
	"github.com/term-llm/term-llm/internal/llm/core"
)

func responsesAudioURL(b64 string) string {
	return "data:" + core.WAVMediaType + ";base64," + b64
}

// responsesOrderedToolOutput keeps text adjacent to the samples it describes.
// Plain text (including an empty tool result) keeps the old string wire shape.
func responsesOrderedToolOutput(result *core.ToolResult) []ResponsesToolOutputPart {
	var parts []ResponsesToolOutputPart
	hasMedia, hasText := false, false
	for _, part := range core.ToolResultContentParts(result) {
		switch part.Type {
		case core.ToolContentPartText:
			if part.Text != "" {
				parts = append(parts, ResponsesToolOutputPart{Type: "input_text", Text: part.Text})
				hasText = true
			}
		case core.ToolContentPartImageData:
			if mediaType, encoded, ok := core.ToolResultImageData(part); ok {
				parts = append(parts, ResponsesToolOutputPart{Type: "input_image", ImageURL: "data:" + mediaType + ";base64," + encoded, Detail: imageDetail(part.ImageData.Detail)})
				hasMedia = true
			}
		case core.ToolContentPartAudioData:
			// Audio has already been validated and normalized by request preflight.
			if part.AudioData != nil && part.AudioData.Base64 != "" {
				parts = append(parts, ResponsesToolOutputPart{Type: "input_audio", AudioURL: responsesAudioURL(part.AudioData.Base64)})
				hasMedia = true
			}
		}
	}
	if !hasMedia {
		return nil
	}
	if !hasText && result.Content != "" {
		parts = append([]ResponsesToolOutputPart{{Type: "input_text", Text: result.Content}}, parts...)
	}
	return parts
}
