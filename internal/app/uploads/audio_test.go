package uploads

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestAudioReferencePartResolvesWithoutSerializingBytes(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	raw, err := base64.StdEncoding.DecodeString("UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := StoreReference(context.Background(), "voice.wav", "application/octet-stream", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := json.Marshal(ref.UploadID)
	part, err := ParseReferencePart(map[string]json.RawMessage{"type": json.RawMessage(`"input_upload"`), "upload_id": id})
	if err != nil {
		t.Fatal(err)
	}
	if !core.IsAudioFilePart(part) || part.FileData.Base64 != "" || part.FileData.MediaType != core.WAVMediaType || part.FileData.DurationMS != 1 || part.FileData.UploadID != ref.UploadID || part.FileData.SizeBytes != int64(len(raw)) {
		t.Fatalf("reference part = %#v", part.FileData)
	}
	if _, err := StoreAudioPart(context.Background(), "bad.wav", core.WAVMediaType, []byte("RIFF")); !errors.Is(err, ErrInvalidUpload) {
		t.Fatalf("malformed attachment = %v, want invalid upload", err)
	}
}
