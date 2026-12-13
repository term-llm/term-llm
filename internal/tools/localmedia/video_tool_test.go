package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/mediafixture"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

type videoReadPolicy struct {
	err error
	got string
}

func (p *videoReadPolicy) ApproveFile(_ context.Context, path string) (string, os.FileInfo, error) {
	p.got = path
	if p.err != nil {
		return "", nil, p.err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(resolved)
	return resolved, info, err
}
func (*videoReadPolicy) ApprovalError(error) core.ToolOutput {
	panic("native video must not forward raw diagnostics")
}
func TestVideoToolApprovalAndIdentity(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	clip := mediafixture.MP4("isom", "vide")
	part, err := uploadstore.StoreVideoPart(t.Context(), "movie.mp4", "video/mp4", clip)
	if err != nil {
		t.Fatal(err)
	}
	ctx := core.ContextWithVideoUpload(t.Context(), part.FileData.UploadID)
	args := json.RawMessage(`{"type":"video_metadata_call","path":"/private/other.mp4","video_id":"/private/other.mp4"}`)
	p := &videoReadPolicy{err: errors.New("/private/policy")}
	tool := NewInspectTool(p)
	out, err := tool.Execute(ctx, args)
	if err != nil || !out.IsError || strings.Contains(out.Content, "private") || p.got != part.FilePath || len(tool.calls) != 0 {
		t.Fatalf("approval bypass or leaked diagnostic: %v %v", out, err)
	}
	p.err = nil
	clip[len(clip)-1] ^= 1
	if err := os.WriteFile(part.FilePath, clip, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(part.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !errors.Is(uploadstore.VerifyVideo(ctx, part.FileData.UploadID, f), uploadstore.ErrInvalidUpload) {
		t.Fatal("replacement accepted")
	}
	out, err = tool.Execute(ctx, args)
	if err != nil || !out.IsError || len(out.ContentParts) > 0 || strings.Contains(out.Content, part.FilePath) {
		t.Fatal("changed upload exposed")
	}
}
