package ask

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestAskAudioFileAndStdinKeepApprovedOriginal(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	raw, err := base64.StdEncoding.DecodeString("UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "recording.wav")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stdin := range []bool{true, false} {
		files := []string{path}
		if stdin {
			files = nil
		}
		prepared, err := PrepareInput("Listen to the recording", files, bytes.NewReader(raw), stdin, testAskConfig())
		if err != nil {
			t.Fatal(err)
		}
		CleanupPreparedInput(prepared)
		var file *core.ToolFileData
		for _, part := range prepared.Message.Parts {
			if core.IsAudioFilePart(part) {
				file = part.FileData
			}
		}
		if file == nil || file.Base64 != "" || file.DurationMS != 1 {
			t.Fatalf("stdin %t: file = %#v", stdin, file)
		}
		if _, _, restored, err := uploads.ResolveReference(file.UploadID); err != nil || !bytes.Equal(restored, raw) {
			t.Fatalf("stdin %t: approved original unavailable after cleanup: %v", stdin, err)
		}
	}
}
