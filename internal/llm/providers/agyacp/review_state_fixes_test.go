package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func readManifest(t *testing.T, p *Provider) providerState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(p.state.SessionDir, "term-llm-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state providerState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestDeleteEmptyOwnerPreservesOwnerlessProfiles(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	p.state.SessionID = "ownerless-native"
	if err := p.saveManifest(""); err != nil {
		t.Fatal(err)
	}
	p.auxiliary = func(context.Context, string, ...string) *exec.Cmd { t.Fatal("empty owner invoked cleanup"); return nil }
	for _, delete := range []func(context.Context, string) error{p.deleteSession, DeleteSession} {
		if err := delete(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p.state.SessionDir); err != nil {
			t.Fatalf("ownerless profile removed: %v", err)
		}
	}
}

func TestConversationCleanupAlwaysHasBoundedContext(t *testing.T) {
	p := fixtureProvider(t)
	for _, parent := range []context.Context{nil, context.Background()} {
		p.auxiliary = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 15*time.Second {
				t.Fatalf("unbounded cleanup context: %v, %v", deadline, ok)
			}
			return exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestACPHelper$", "--", "--agy-fixture"}, args...)...)
		}
		if err := p.cleanConversations(parent, []string{"native"}); err != nil {
			t.Fatal(err)
		}
	}
	// The shorter caller deadline remains authoritative and kills a blocked CLI.
	parent, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	deadline, _ := parent.Deadline()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	p.auxiliary = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		got, _ := ctx.Deadline()
		if !got.Equal(deadline) {
			t.Fatalf("caller deadline lost: %v != %v", got, deadline)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestACPHelper$", "--", "--agy-fixture", "acp")
		cmd.Stdin = reader // Keep stdin open without sending a frame.
		return cmd
	}
	if err := p.cleanConversations(parent, []string{"native"}); err == nil || !errors.Is(parent.Err(), context.DeadlineExceeded) {
		t.Fatalf("cleanup did not time out: %v", err)
	}
}

func TestMissingForkParentReplaysFreshSession(t *testing.T) {
	p := fixtureProvider(t)
	req := request("original first turn")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.SessionID = "branch"
	req.Messages = append(req.Messages, user("branch turn"))
	scripted(t, map[string]any{"session/fork": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "Conversation not found: deleted-parent"}}}})
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	log := logText(t)
	if strings.Count(log, `"method":"session/new"`) != 2 || p.state.ForkFrom != "" {
		t.Fatalf("missing fork did not recover: %s", log)
	}
	lines := strings.Split(strings.TrimSpace(log), "\n")
	var lastPrompt string
	for _, line := range lines {
		if strings.Contains(line, `"method":"session/prompt"`) {
			lastPrompt = line
		}
	}
	if !strings.Contains(lastPrompt, "original first turn") || !strings.Contains(lastPrompt, "branch turn") {
		t.Fatalf("fresh session did not replay transcript: %s", lastPrompt)
	}
}

func TestRetriedForkRejectsChangedTranscript(t *testing.T) {
	p := fixtureProvider(t)
	req := request("original")
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	oldDir := p.state.SessionDir
	p.state = providerState{Format: "acp", Owner: req.SessionID, SessionDir: oldDir, ForkFrom: "parent-native", MessagesSent: len(req.Messages), TranscriptID: transcriptID(req.Messages)}
	req.Messages[1] = user("replacement")
	if err := p.prepareState(req); err != nil {
		t.Fatal(err)
	}
	if p.state.ForkFrom != "" || p.state.MessagesSent != 0 || p.state.SessionDir == oldDir {
		t.Fatalf("changed transcript retained pending fork: %+v", p.state)
	}
}

func TestForkOpensSessionWithoutListOrResume(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.SessionID = "branch"
	req.Messages = append(req.Messages, user("fork"))
	scripted(t, map[string]any{
		"session/list":   []any{map[string]any{"result": map[string]any{"sessions": []any{}}}},
		"session/resume": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "Authentication required"}}},
		"session/fork":   []any{map[string]any{"result": map[string]any{"sessionId": "fork-session", "configOptions": json.RawMessage(fixtureOptions)}}},
	})
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	log := logText(t)
	if p.state.SessionID != "fork-session" || strings.Contains(log, `"method":"session/list"`) || strings.Contains(log, `"method":"session/resume"`) || strings.Count(log, `"method":"session/new"`) != 1 {
		t.Fatalf("fork reopened or abandoned: %s", log)
	}
	if p.process.options["model"].Current != "gemini-4-neon" {
		t.Fatal("fork config options not accepted")
	}
	if readManifest(t, p).SessionID != "fork-session" {
		t.Fatal("fork ownership missing")
	}
	// A later process restart really does require resume; failure retains ownership.
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	scripted(t, map[string]any{
		"session/list":   []any{map[string]any{"result": map[string]any{"sessions": []map[string]string{{"sessionId": "fork-session"}}}}},
		"session/resume": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "Authentication required"}}},
	})
	req.Messages = append(req.Messages, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "after restart"}}})
	if _, err := drain(t, p, req, ""); err == nil {
		t.Fatal("expected restart resume failure")
	}
	if p.state.SessionID != "fork-session" || readManifest(t, p).SessionID != "fork-session" {
		t.Fatal("restart failure orphaned fork")
	}
}

func TestPromptAuthenticationRejectionIsRetryable(t *testing.T) {
	p := fixtureProvider(t)
	req := restartFixture(t, p)
	scripted(t, map[string]any{"session/prompt": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "Authentication required"}}}})
	if _, err := drain(t, p, req, ""); err == nil || !strings.Contains(err.Error(), "agy-login") {
		t.Fatalf("auth guidance: %v", err)
	}
	state := readManifest(t, p)
	if p.state.InFlight || state.InFlight || state.PendingTranscriptID != "" {
		t.Fatalf("auth rejection wedged manifest: %+v", state)
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("retry after auth rejection refused: %v", err)
	}
}
