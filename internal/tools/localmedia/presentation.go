package localmedia

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mediatype"
)

// PresentationOutput describes a registered artifact without sending its bytes to the model.
func PresentationOutput(reference, mediaType, requestedPath, sourcePath, storedPath, rawCaption string) core.ToolOutput {
	name := filepath.Base(requestedPath)
	caption := sanitizeMediaCaption(rawCaption)
	uri := "term-llm-media://" + reference
	var result strings.Builder
	fmt.Fprintf(&result, "Media ready (%s).\n\n", mediaType)
	result.WriteString("To embed it in your response, use this exact URL in Markdown image syntax, even for audio or documents:\n\n")
	fmt.Fprintf(&result, "%s\n\n", uri)
	result.WriteString("Choose concise, descriptive alt text appropriate to the surrounding response (for example, “Listen to the narrated summary”), and place the Markdown on its own line. Do not substitute a local path or write a raw media tag.\n")
	fmt.Fprintf(&result, "Example: ![descriptive alt text](%s)\n", uri)
	if caption != "" {
		fmt.Fprintf(&result, "Suggested alt text: %s\n", caption)
	}
	return core.ToolOutput{
		Content: result.String(),
		Media: []core.MediaArtifact{{
			Reference:  reference,
			SourcePath: sourcePath,
			StoredPath: storedPath,
			MediaType:  mediaType,
			Name:       name,
			Caption:    caption,
		}},
	}
}

func NewPresentationReference() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func sanitizeMediaCaption(value string) string {
	value = strings.ToValidUTF8(value, "")
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, value))
	if len(value) > 500 {
		value = value[:500]
		for len(value) > 0 && !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	return strings.Join(strings.Fields(value), " ")
}

// InspectPresentation detects the published format. HTML and Markdown are
// explicitly opted into by filename.
func InspectPresentation(f *os.File, size int64, path string) (mediatype.Format, error) {
	format, ok := mediatype.DocumentForExtension(filepath.Ext(path))
	if !ok {
		return mediatype.InspectWithTextFallback(f, size)
	}
	if size > format.MaxBytes {
		// Execute reports the format-specific limit without reading oversized files.
		return format, nil
	}
	if format.MIME == mediatype.MarkdownMIME {
		return mediatype.InspectMarkdown(f, size)
	}
	return mediatype.InspectHTML(f, size)
}
