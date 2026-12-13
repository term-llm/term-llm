package uploads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// ParseInlinePart accepts legacy data URLs only. Reference identities and
// recording metadata are always assigned by the server, not the client.
func ParseInlinePart(kind string, part map[string]json.RawMessage) (core.Part, error) {
	if len(part["upload_id"]) != 0 {
		return core.Part{}, fmt.Errorf("%w: use input_upload for references", ErrInvalidUpload)
	}
	filename := partString(part["filename"])
	var data string
	if kind == "input_file" {
		if filename == "" {
			filename = "upload"
		}
		filename = llm.EmbeddedFileDisplayName(filename)
		data = partString(part["file_data"])
	} else {
		data = jsonImageURL(part["image_url"])
	}
	if !strings.HasPrefix(data, "data:") {
		return core.Part{}, fmt.Errorf("attachment %q must use an inline data URL", filename)
	}
	mt, b64 := ParseDataURL(data)
	mt = NormalizeMediaType(filename, mt, nil)
	if mt == "" || b64 == "" {
		return core.Part{}, fmt.Errorf("attachment %q has an empty or malformed data URL", filename)
	}
	if kind == "input_file" || !IsLLMImageType(mt) {
		return ParseUploadedFilePart(filename, mt, b64)
	}
	if filename == "" {
		filename = "image"
	}
	raw, err := DecodeFile(filename, StripBase64Newlines(b64))
	if err != nil {
		return core.Part{}, fmt.Errorf("decode attachment %q: %w", filename, err)
	}
	path, err := SaveBytes(filename, raw)
	if err != nil {
		return core.Part{}, fmt.Errorf("save attachment %q: %w", filename, err)
	}
	return ImagePart(raw, mt, path), nil
}

func jsonImageURL(raw json.RawMessage) string {
	if s := partString(raw); s != "" {
		return s
	}
	var value struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &value); err == nil {
		return strings.TrimSpace(value.URL)
	}
	return ""
}

// ParseUploadedFilePart stores any file independently of provider comprehension.
// Providers decide whether FileData can travel natively; Text is the safe fallback.
func ParseUploadedFilePart(filename, mediaType, b64 string) (core.Part, error) {
	filename = llm.EmbeddedFileDisplayName(filename)
	b64 = StripBase64Newlines(b64)
	raw, err := DecodeFile(filename, b64)
	if err != nil {
		return core.Part{}, fmt.Errorf("decode attachment %q: %w", filename, err)
	}
	mediaType = NormalizeMediaType(filename, mediaType, raw)
	if core.AudioMediaType(mediaType) != "" {
		return StoreAudioPart(context.Background(), filename, mediaType, raw)
	}
	if mt := uploadstore.VideoMediaType(raw); mt != "" {
		return uploadstore.StoreVideoPart(context.Background(), filename, mt, raw)
	}
	path, err := SaveBytes(filename, raw)
	if err != nil {
		return core.Part{}, fmt.Errorf("save attachment %q: %w", filename, err)
	}
	return FilePart(filename, mediaType, path, raw, b64), nil
}
