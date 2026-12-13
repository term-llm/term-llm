package mcpcontent

import (
	"encoding/base64"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mcphttp"
)

// Parts converts tool content parts to MCP blocks in their original order, so
// labels such as "Frame at 500 ms." stay adjacent to the image they describe.
// Adjacent text is merged with newlines, unsupported or invalid images are
// skipped, and audio (which MCP clients cannot forward to the model) becomes
// core.AudioUnsupportedNotice in place. When no text part survives, caption
// (usually ToolOutput.Content) leads the blocks.
func Parts(content []core.ToolContentPart, caption string) []mcphttp.ContentPart {
	var parts []mcphttp.ContentPart
	omittedAudio := false
	for _, part := range content {
		switch part.Type {
		case core.ToolContentPartText:
			parts = AppendText(parts, part.Text)
		case core.ToolContentPartAudioData:
			if !omittedAudio {
				omittedAudio = true
				parts = AppendText(parts, core.AudioUnsupportedNotice)
			}
		case core.ToolContentPartImageData:
			if image, ok := ImagePart(part); ok {
				parts = append(parts, image)
			}
		}
	}
	if caption != "" && Text(parts) == "" {
		parts = append([]mcphttp.ContentPart{{Type: mcphttp.ContentPartText, Text: caption}}, parts...)
	}
	return parts
}

// Text joins the text blocks of parts with newlines.
func Text(parts []mcphttp.ContentPart) string {
	var texts []string
	for _, part := range parts {
		if part.Type == mcphttp.ContentPartText {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// HasImage reports whether parts contain an image block.
func HasImage(parts []mcphttp.ContentPart) bool {
	for _, part := range parts {
		if part.Type == mcphttp.ContentPartImage {
			return true
		}
	}
	return false
}

// AppendText adds text to a trailing text block, or starts a new block after an
// image. Adjacent texts are newline-separated so labels do not run together.
func AppendText(parts []mcphttp.ContentPart, text string) []mcphttp.ContentPart {
	if text == "" {
		return parts
	}
	if n := len(parts); n > 0 && parts[n-1].Type == mcphttp.ContentPartText {
		if !strings.HasPrefix(text, "\n") && !strings.HasSuffix(parts[n-1].Text, "\n") {
			text = "\n" + text
		}
		parts[n-1].Text += text
		return parts
	}
	return append(parts, mcphttp.ContentPart{Type: mcphttp.ContentPartText, Text: strings.TrimLeft(text, "\n")})
}

// ImagePart decodes a supported image part into an MCP image block. Invalid
// base64 and unsupported media types are rejected.
func ImagePart(part core.ToolContentPart) (mcphttp.ContentPart, bool) {
	mediaType, base64Data, ok := core.ToolResultImageData(part)
	if !ok {
		return mcphttp.ContentPart{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil || len(raw) == 0 {
		return mcphttp.ContentPart{}, false
	}
	return mcphttp.ContentPart{Type: mcphttp.ContentPartImage, MIMEType: mediaType, Data: raw}, true
}
