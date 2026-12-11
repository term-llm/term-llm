package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

func scripted(t *testing.T, steps any) {
	t.Helper()
	data, err := json.Marshal(steps)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM_LLM_AGY_TEST_RESPONSES", string(data))
}
func TestReviewNoticeShapeAndRetrySettlement(t *testing.T) {
	long := "This documentation explains rate limits, quota exceeded, and Terms of Service violations. " + strings.Repeat("Ordinary explanatory prose. ", 100)
	for _, text := range []string{long, "The quota limit can be configured.", "Quote: Quota exceeded", "We handle RESOURCE_EXHAUSTED: capacity unavailable gracefully."} {
		if err := agentTextError(text); err != nil {
			t.Fatalf("normal answer mapped: %v", err)
		}
	}
	if err := agentTextError("Quota exceeded", true); err != nil {
		t.Fatal("tool turn notice interpreted as API error")
	}
	p := fixtureProvider(t)
	scripted(t, map[string]any{"session/prompt": []any{map[string]any{"text": "Quota exceeded"}}})
	req := request("hello")
	_, err := drain(t, p, req, "")
	var rate *core.RateLimitError
	if !errors.As(err, &rate) {
		t.Fatalf("%v", err)
	}
	if p.state.InFlight || p.state.PendingTranscriptID != "" {
		t.Fatal("mapped notice retained pending request")
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("retry refused: %v", err)
	}
}
func TestReviewPermissionMembershipNoTitleAndRejectEmptyID(t *testing.T) {
	p := fixtureProvider(t)
	p.active = &turn{ctx: context.Background(), sessionID: "safe", registered: map[string]bool{"echo": true, "read_spill": true}, permissions: map[string]string{}}
	defer func() { p.active = nil }()
	h := &handler{provider: p}
	cases := []struct {
		name, title, id  string
		ephemeral, allow bool
	}{{"mcp_term-llm_echo", "", "id", false, true}, {"mcp_term-llm_unknown", "", "id", false, false}, {"", "mcp_term-llm_echo", "id", false, false}, {"mcp_term-llm_echo", "", "", false, false}, {"mcp_term-llm_echo", "", "id", true, false}}
	for _, tc := range cases {
		p.active.req.Ephemeral = tc.ephemeral
		data, _ := json.Marshal(map[string]any{"sessionId": "safe", "toolCall": map[string]string{"name": tc.name, "title": tc.title, "toolCallId": tc.id}, "options": []map[string]string{{"optionId": "reject-always", "kind": "reject_always"}, {"optionId": "reject-once", "kind": "reject_once"}, {"optionId": "allow", "kind": "allow_once"}}})
		result, rpcErr := h.HandleRequest(context.Background(), "session/request_permission", data)
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		raw, _ := json.Marshal(result)
		want := "reject-once"
		if tc.allow {
			want = "allow"
		}
		if !strings.Contains(string(raw), `"optionId":"`+want+`"`) {
			t.Fatalf("%+v: %s", tc, raw)
		}
	}
}
func TestReviewNotificationBackpressureDoesNotLockClose(t *testing.T) {
	p := fixtureProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan core.Event)
	p.active = &turn{ctx: ctx, sessionID: "safe", send: stream.NewSender(ctx, ch), cancelTools: cancel}
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(entered)
		(&handler{provider: p}).HandleNotification(ctx, "session/update", json.RawMessage(`{"sessionId":"safe","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"blocked"}}}`))
		close(done)
	}()
	<-entered
	closed := make(chan struct{})
	go func() { _ = p.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close deadlocked under notification backpressure")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notification send stayed blocked")
	}
	p.active = nil
}
func TestReviewInlineFlushIDsFailuresAndSiblingCancellation(t *testing.T) {
	p := fixtureProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &turn{ctx: ctx, cancelTools: cancel, running: map[string]bool{}, cancelSignal: make(chan struct{}, 1)}
	_, fired, _ := p.updateTool(turn, sessionUpdate{Status: "completed"})
	if fired {
		t.Fatal("empty IDs triggered cancellation")
	}
	turn.flushID = "flush"
	turn.running["sibling"] = true
	_, fired, _ = p.updateTool(turn, sessionUpdate{ToolCallID: "flush", Status: "failed"})
	if !fired || !turn.dirtyBoundary || ctx.Err() == nil {
		t.Fatal("failed flushing tool did not cancel siblings and dirty boundary")
	}
	p.finishState(request("hello"), turn, "cancelled")
	if !p.state.InFlight {
		t.Fatal("interrupted siblings were treated as a clean boundary")
	}
}
func TestReviewInlineSettlementEndTurnAndRPCError(t *testing.T) {
	for _, mode := range []string{"end", "error"} {
		t.Run(mode, func(t *testing.T) {
			p := fixtureProvider(t)
			t.Setenv("TERM_LLM_AGY_TEST_FLUSH", "1")
			if mode == "end" {
				t.Setenv("TERM_LLM_AGY_TEST_CANCEL_END", "1")
			} else {
				t.Setenv("TERM_LLM_AGY_TEST_CANCEL_ERROR", "1")
			}
			req := request("call tool")
			req.Tools = []core.ToolSpec{{Name: "echo", Schema: map[string]any{"type": "object"}}}
			p.RequestInlineFlush()
			_, err := drain(t, p, req, "result")
			if mode == "end" && err != nil {
				t.Fatalf("end_turn rejected: %v", err)
			}
			if mode == "error" && (err == nil || !strings.Contains(err.Error(), "synthetic cancel failure")) {
				t.Fatalf("RPC error lost: %v", err)
			}
		})
	}
}
func TestReviewTruncationMarkersOnly(t *testing.T) {
	for _, text := range []string{"The answer discusses truncated strings.", "truncated", `{"text":"Not truncated at all"}`} {
		if agyTruncated(json.RawMessage(text)) {
			t.Fatal(text)
		}
	}
	for _, text := range []string{"The tool's output was truncated due to being too long", "The output was large and was saved to: file://synthetic"} {
		if !agyTruncated(json.RawMessage(text)) {
			t.Fatal(text)
		}
	}
}
func TestReviewDeclaredWorkspaceDoesNotEnterTransportParams(t *testing.T) {
	p := fixtureProvider(t)
	if _, err := drain(t, p, request("hello"), ""); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(logText(t), "\n") {
		if strings.Contains(line, `"method":"launch"`) || strings.Contains(line, `"method":"session/new"`) {
			if strings.Contains(line, "additionalDirectories") || strings.Contains(line, "--add-dir") {
				t.Fatal(line)
			}
		}
	}
}

func TestReviewFlushCancelsEngineOwnedSibling(t *testing.T) {
	p := fixtureProvider(t)
	t.Setenv("TERM_LLM_AGY_TEST_FLUSH", "1")
	t.Setenv("TERM_LLM_AGY_TEST_PARALLEL", "1")
	started, stopped := make(chan struct{}), make(chan struct{})
	registry := engine.NewToolRegistry()
	block := &namedTool{name: "block", run: func(ctx context.Context) (core.ToolOutput, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return core.ToolOutput{}, ctx.Err()
	}}
	echo := &namedTool{name: "echo", run: func(ctx context.Context) (core.ToolOutput, error) {
		select {
		case <-started:
		case <-ctx.Done():
			return core.ToolOutput{}, ctx.Err()
		}
		p.RequestInlineFlush()
		return core.TextOutput("flush complete"), nil
	}}
	registry.Register(block)
	registry.Register(echo)
	req := request("call tool")
	req.Tools = []core.ToolSpec{echo.Spec(), block.Spec()}
	req.ParallelToolCalls = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := engine.NewEngine(p, registry).Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for {
		event, err := s.Recv()
		if err != nil {
			break
		}
		if event.Type == core.EventDone {
			break
		}
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("inline flush did not cancel engine-owned sibling")
	}
	if !p.state.InFlight {
		t.Fatal("cancelled sibling was accepted as clean native boundary")
	}
}

type namedTool struct {
	name string
	run  func(context.Context) (core.ToolOutput, error)
}

func (t *namedTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Schema: map[string]any{"type": "object"}}
}
func (t *namedTool) Preview(json.RawMessage) string { return t.name }
func (t *namedTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	return t.run(ctx)
}
