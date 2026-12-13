package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/mediafixture"
)

func TestInspectMediaDeniesUnapprovedFiles(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Denial must happen before decoder lookup.
	dir := t.TempDir()
	for _, name := range []string{"attachment.wav", "sibling.wav"} {
		if err := os.WriteFile(filepath.Join(dir, name), mediafixture.WAV(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mgr := newApprovalAutoTestManager(NewToolPermissions())
	mgr.SetApprovalMode(ModeAuto)
	mgr.SetPolicyReviewFunc(func(_ context.Context, r PolicyReviewRequest) (PolicyDecision, error) {
		if r.ToolName != InspectMediaToolName {
			t.Errorf("approval saw the wrong tool name: %s", r.ToolName)
		}
		return PolicyDecision{Allowed: false, Rationale: "not approved"}, nil
	}, nil)
	if err := mgr.AddReadFile(filepath.Join(dir, "attachment.wav")); err != nil {
		t.Fatal(err)
	}
	tool := NewInspectMediaTool(mgr, &ToolConfig{BaseDir: dir})
	assertInspectMediaError(t, tool, `{"path":"attachment.wav"}`, "ffprobe is unavailable")
	assertInspectMediaError(t, tool, `{"path":"sibling.wav","mode":"read","start_ms":0,"end_ms":50,"include_audio":true}`, "PERMISSION_DENIED")
	assertInspectMediaError(t, NewInspectMediaTool(nil, &ToolConfig{BaseDir: dir}), `{"path":"attachment.wav"}`, "PERMISSION_DENIED")
	if err := os.Symlink("sibling.wav", filepath.Join(dir, "alias.wav")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	assertInspectMediaError(t, tool, `{"path":"alias.wav"}`, "PERMISSION_DENIED")
}

func TestInspectMediaRegisteredAsOptInReadTool(t *testing.T) {
	mgr, err := NewToolManager(&ToolConfig{Enabled: []string{"inspect_media"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := mgr.Registry.Get("inspect_media")
	if !ok || tool.Spec().Name != "inspect_media" || GetToolKind("inspect_media") != KindRead {
		t.Fatal("inspect_media not registered as a read tool")
	}
}

func assertInspectMediaError(t *testing.T, tool core.Tool, args, want string) {
	t.Helper()
	out, err := tool.Execute(t.Context(), json.RawMessage(args))
	if err != nil || !out.IsError || !strings.Contains(out.Content, want) || len(out.ContentParts) != 0 || len(out.Media) != 0 {
		t.Fatalf("inspect_media(%s) = %+v, %v; want %q and no samples", args, out, err, want)
	}
}
