package uploadstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mediatype"
)

// VideoMediaType recognizes self-contained video by content, not a filename
// or a client-supplied MIME type. Audio-only MP4/WebM is not a video grant.
func VideoMediaType(raw []byte) string {
	if len(raw) < 8 || (string(raw[4:8]) != "ftyp" && !bytes.HasPrefix(raw, []byte{0x1a, 0x45, 0xdf, 0xa3})) {
		return ""
	}
	if f, err := mediatype.Inspect(bytes.NewReader(raw), int64(len(raw))); err == nil && (f.MIME == "video/mp4" || f.MIME == "video/webm") {
		return f.MIME
	}
	return ""
}

// StoreVideoPart stages an explicit attachment for local reads and resume.
// Keep the original out of both the transcript and generic document upload.
func StoreVideoPart(ctx context.Context, filename, mediaType string, raw []byte) (core.Part, error) {
	ref, err := StoreReference(ctx, filename, mediaType, bytes.NewReader(raw), func(_, mt string, _ []byte) string { return mt })
	if err != nil {
		return core.Part{}, err
	}
	path, err := VideoPath(ref.UploadID)
	if err != nil {
		return core.Part{}, err
	}
	return VideoReferencePart(ref, path), nil
}

func VideoReferencePart(ref Reference, path string) core.Part {
	return core.Part{Type: core.PartFile, FilePath: path,
		Text:     fmt.Sprintf("[Video attachment: %q. Contents not included. Use inspect_media on %q if available.]", ref.Filename, path),
		FileData: &core.ToolFileData{Filename: ref.Filename, MediaType: ref.MediaType, SizeBytes: ref.SizeBytes, UploadID: ref.UploadID}}
}

// VideoPath is derived exclusively from the local upload, never the wire video ID.
func VideoPath(id string) (string, error) {
	if !IsReferenceID(id) {
		return "", ErrInvalidUpload
	}
	dir, err := appdata.GetDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "uploads", id), nil
}

// VerifyVideo checks the very same approved descriptor the decoder will inherit.
func VerifyVideo(ctx context.Context, id string, file *os.File) error {
	if !IsReferenceID(id) {
		return ErrInvalidUpload
	}
	root, err := referenceRoot(false)
	if err != nil {
		return err
	}
	defer root.Close()
	meta, err := readReferenceMetadata(root, id)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx, io.NewSectionReader(file, 0, MaxAttachmentBytes+1)})
	if err != nil || n != meta.SizeBytes || hex.EncodeToString(h.Sum(nil)) != meta.SHA256 {
		return ErrInvalidUpload
	}
	return nil
}
