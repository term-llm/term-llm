package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCmdExportHasNoEmptySections(t *testing.T) {
	m := newCmdTestModel(&mockStore{})
	m.sess = &session.Session{ID: "export"}
	for _, msg := range []core.Message{
		core.SystemText("system prompt"),
		core.UserText("question"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "read_file"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call", Name: "read_file", Content: "tool output"}}}},
		core.ModelSwapEventMessage(core.ModelSwapMarker{FromModel: "old", ToModel: "new", Status: core.ModelSwapSucceeded}),
		core.AssistantText("answer"),
	} {
		m.messages = append(m.messages, *session.NewMessage(m.sess.ID, msg, -1))
	}

	path := filepath.Join(t.TempDir(), "export.md")
	m.cmdExport([]string{path})
	data, err := os.ReadFile(path)
	must.NoErr(t, err)
	_, body, _ := strings.Cut(string(data), "\n---\n\n")
	if want := "## ❯\n\nquestion\n---\n\n## 🤖 Assistant\n\nanswer\n\n---\n\n"; body != want {
		t.Fatalf("export body = %q, want %q", body, want)
	}
}
