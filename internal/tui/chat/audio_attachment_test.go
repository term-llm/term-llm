package chat

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/mediafixture"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

func TestChatAudioFileBecomesStructuredAttachment(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	raw, err := base64.StdEncoding.DecodeString("UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "recording.wav")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	attached, err := AttachFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := Model{files: []FileAttachment{*attached}}
	parts, text, display, names := m.explicitAttachmentParts()
	if text != "" || !strings.Contains(display, "recording.wav") || len(names) != 1 || len(parts) != 1 || !core.IsAudioFilePart(parts[0]) || parts[0].FileData.Base64 != "" {
		t.Fatal("recording should be represented as an attachment, not pasted text")
	}
	if _, _, resumed, err := uploadstore.ResolveReference(parts[0].FileData.UploadID); err != nil || !bytes.Equal(raw, resumed) {
		t.Fatalf("durable original unavailable: %v", err)
	}
}

func TestChatVideoAttachment(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, mediafixture.MP4("isom", "vide"), 0600); err != nil {
		t.Fatal(err)
	}
	attached, err := AttachFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := Model{files: []FileAttachment{*attached}}
	parts, text, display, _ := m.explicitAttachmentParts()
	if text != "" || !strings.Contains(display, "Video attachment") || len(parts) != 1 || parts[0].FileData == nil || !uploadstore.IsReferenceID(parts[0].FileData.UploadID) {
		t.Fatal("video must be staged, not pasted")
	}
}
