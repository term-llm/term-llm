package mcphttp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func TestServerAsyncServeFailure(t *testing.T) {
	dir := t.TempDir()
	stop, err := runtimeoutput.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	s := NewServer(func(context.Context, string, json.RawMessage) (ToolResult, error) {
		return ToolResult{}, nil
	})
	defer s.Stop(context.Background())
	start := func() string {
		t.Helper()
		_, token, err := s.Start(t.Context(), nil)
		if err != nil || !s.Alive() {
			t.Fatalf("start: %v, alive=%t", err, s.Alive())
		}
		return token
	}
	for _, explicitStop := range []bool{true, false} {
		token := start()
		// Break Accept outside Stop, simulating a fatal Serve failure.
		done := s.serveDone
		if err := s.listener.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("server failed to exit")
		}
		if s.Alive() || s.URL() != "" || s.Token() != "" {
			t.Fatal("failed listener is still advertised")
		}
		log, err := os.ReadFile(filepath.Join(dir, "tui.log"))
		if err != nil || !strings.Contains(string(log), "stopped unexpectedly") || strings.Contains(string(log), token) {
			t.Fatalf("expected safe listener warning: %v", err)
		}
		if explicitStop {
			if err := s.Stop(t.Context()); err != nil || s.server != nil || s.listener != nil {
				t.Fatalf("failed listener not cleaned up: %v", err)
			}
		}
	}
	start() // Restart without Stop after the second failure.
}

func TestServerMilestoneObserver(t *testing.T) {
	var mu sync.Mutex
	var timeline []Milestone
	record := func(m Milestone) {
		mu.Lock()
		defer mu.Unlock()
		timeline = append(timeline, m)
	}
	s := NewServer(func(context.Context, string, json.RawMessage) (ToolResult, error) {
		record("executor")
		return ToolResult{Content: "ok"}, nil
	})
	url, token, err := s.Start(t.Context(), []ToolSpec{{Name: "alpha", Schema: map[string]any{"type": "object"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	s.SetMilestoneObserver(record)
	client := connectTestMCPClient(t, url, token, nil)
	if _, err := client.ListTools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	s.SetMilestoneObserver(nil)
	if _, err := client.ListTools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []Milestone{MilestoneInitialize, MilestoneToolsList, MilestoneToolsCall, "executor"}
	if !slices.Equal(timeline, want) {
		t.Fatalf("got %v, want %v", timeline, want)
	}
}
