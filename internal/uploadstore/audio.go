package uploadstore

import (
	"bytes"
	"context"
	"fmt"
	"mime"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/filemime"
)

// StoreAudioPart stages an explicitly attached recording in the same immutable
// original store as input_upload, not in the transient CLI scratch files.
func StoreAudioPart(ctx context.Context, filename, mediaType string, raw []byte) (core.Part, error) {
	if len(raw) > MaxAttachmentBytes {
		return core.Part{}, ErrUploadTooLarge
	}
	mediaType = NormalizeAudioMediaType(filename, mediaType, raw)
	part, err := AudioReferencePart(ctx, Reference{Filename: filename, MediaType: mediaType, SizeBytes: int64(len(raw))}, "", raw)
	if err != nil {
		return core.Part{}, err
	}
	ref, err := StoreReference(ctx, filename, mediaType, bytes.NewReader(raw), NormalizeAudioMediaType)
	if err != nil {
		return core.Part{}, err
	}
	dataDir, err := appdata.GetDataDir()
	if err != nil {
		return core.Part{}, err
	}
	part.FilePath = filepath.Join(dataDir, "uploads", ref.UploadID)
	part.FileData.UploadID = ref.UploadID
	return part, nil
}

// AudioReferencePart builds a recording from verified original upload metadata and bytes.
func AudioReferencePart(ctx context.Context, ref Reference, path string, raw []byte) (core.Part, error) {
	mediaType := core.AudioMediaType(ref.MediaType)
	if mediaType == "" {
		return core.Part{}, fmt.Errorf("%w: expected a recording", ErrInvalidUpload)
	}
	var duration int64
	switch mediaType {
	case core.WAVMediaType, "audio/mpeg", "audio/mp4", "audio/ogg", "audio/webm":
		var err error
		_, duration, err = core.PrepareAudio(ctx, mediaType, raw, core.MaxInputAudioBytes)
		if err != nil {
			return core.Part{}, fmt.Errorf("%w: %s", ErrInvalidUpload, err)
		}
	}
	return core.Part{
		Type: core.PartFile, FilePath: path,
		Text:     fmt.Sprintf("[Audio attachment: %q] %s", ref.Filename, core.AudioUnsupportedNotice),
		FileData: &core.ToolFileData{MediaType: mediaType, Filename: ref.Filename, SizeBytes: ref.SizeBytes, DurationMS: duration, UploadID: ref.UploadID},
	}, nil
}

// NormalizeAudioMediaType classifies audio separately from document MIME policy.
func NormalizeAudioMediaType(filename, mediaType string, raw []byte) string {
	if core.HasWAVHeader(raw) {
		return core.WAVMediaType
	}
	if audio := core.AudioMediaType(mediaType); audio != "" {
		return audio
	}
	extension := strings.ToLower(filepath.Ext(filename))
	mt := filemime.NormalizeMediaType(mediaType)
	if (mt == "video/webm" || extension == ".webm") && core.IsAudioOnlyWebM(raw) {
		return "audio/webm"
	}
	// These extensions remain audio even if browser/OS MIME tables are absent
	// or report video/mp4 for an M4A. Generic WebM requires audio-only tracks.
	switch extension {
	case ".wav", ".wave":
		return core.WAVMediaType
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".ogg", ".oga", ".opus":
		if mt != "video/ogg" {
			return "audio/ogg"
		}
	}

	if mt == "" || mt == "application/octet-stream" {
		return core.AudioMediaType(mime.TypeByExtension(extension))
	}
	return ""
}
