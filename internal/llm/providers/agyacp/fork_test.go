package agyacp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestBoundaryForkSendsDeltaResumesWarmAndCleansUpOnClose(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("UNIQUE_PARENT_TURN_ONE_MARKER")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, ok := live.ExportProviderState()
	if !ok {
		t.Fatal("expected exported provider state")
	}
	parentSessionID := live.state.SessionID
	parentDir := live.state.SessionDir

	anchor := append([]core.Message(nil), turn1.Messages...)
	anchor = append(anchor, core.AssistantText("fixture answer"))
	policy := core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "SIDE_POLICY_MARKER"}}}
	sideReq1 := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), anchor...), policy, user("SIDE_QUESTION_ONE")),
	}

	forkedRaw, ok := live.ForkConversationAtBoundary(parentState, sideReq1.Messages)
	if !ok {
		t.Fatal("expected ForkConversationAtBoundary to succeed")
	}
	forked := forkedRaw.(*Provider)
	if _, err := drain(t, forked, sideReq1, ""); err != nil {
		t.Fatal(err)
	}

	// Verify MCP config for the forked helper has no servers (tool-free).
	cfgBytes, err := os.ReadFile(filepath.Join(forked.state.SessionDir, "config", "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Servers map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 0 {
		t.Fatalf("expected empty mcpServers for tool-free fork, got %s", cfgBytes)
	}

	// Turn 1 prompt on the forked session must carry only policy + question 1.
	prompts := loggedMethodParams(t, "session/prompt")
	if len(prompts) != 2 {
		t.Fatalf("prompt count = %d, want 2", len(prompts))
	}
	if strings.Contains(prompts[1], "UNIQUE_PARENT_TURN_ONE_MARKER") {
		t.Fatalf("forked turn 1 replayed parent history: %s", prompts[1])
	}
	if !strings.Contains(prompts[1], "SIDE_POLICY_MARKER") || !strings.Contains(prompts[1], "SIDE_QUESTION_ONE") {
		t.Fatalf("forked turn 1 missing policy/question: %s", prompts[1])
	}

	// Turn 2 on the same forked provider should reuse the warm process and send only question 2.
	sideReq2 := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), sideReq1.Messages...), core.AssistantText("fixture answer"), user("SIDE_QUESTION_TWO")),
	}
	if _, err := drain(t, forked, sideReq2, ""); err != nil {
		t.Fatal(err)
	}
	prompts = loggedMethodParams(t, "session/prompt")
	if len(prompts) != 3 {
		t.Fatalf("prompt count = %d, want 3", len(prompts))
	}
	if strings.Contains(prompts[2], "SIDE_QUESTION_ONE") || strings.Contains(prompts[2], "UNIQUE_PARENT_TURN_ONE_MARKER") {
		t.Fatalf("forked turn 2 replayed prior messages: %s", prompts[2])
	}
	if !strings.Contains(prompts[2], "SIDE_QUESTION_TWO") {
		t.Fatalf("forked turn 2 missing question 2: %s", prompts[2])
	}
	if got := strings.Count(logText(t), `"method":"session/fork"`); got != 1 {
		t.Fatalf("session/fork count = %d, want 1", got)
	}

	// Closing the unpromoted fork removes its temporary session dir and leaves parent untouched.
	forkDir := forked.state.SessionDir
	if err := forked.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(forkDir); !os.IsNotExist(err) {
		t.Fatalf("fork temporary session dir still exists after Close: %v", err)
	}
	if live.state.SessionID != parentSessionID || live.state.SessionDir != parentDir {
		t.Fatalf("live provider state mutated: got %+v", live.state)
	}
	if !strings.Contains(logText(t), `"conversations","clean","-y","fork-session"`) {
		t.Fatalf("expected Close to clean temporary forked conversation, log:\n%s", logText(t))
	}
}

func TestBoundaryForkDeniesAllToolPermissions(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	sideReq := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("call tool now")),
	}
	forkedRaw, ok := live.ForkConversationAtBoundary(parentState, sideReq.Messages)
	if !ok {
		t.Fatal("expected boundary fork")
	}
	forked := forkedRaw.(*Provider)
	defer forked.Close()
	if _, err := drain(t, forked, sideReq, ""); err != nil {
		t.Fatal(err)
	}
	log := logText(t)
	if !strings.Contains(log, `"optionId":"no"`) {
		t.Fatalf("expected tool permission rejection in noTools fork, log:\n%s", log)
	}
	if strings.Contains(log, `"method":"mcp_result"`) {
		t.Fatalf("tool executed in noTools fork, log:\n%s", log)
	}
}

func TestBoundaryForkRefusals(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	validMsgs := append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("side q"))

	// Mismatched prefix.
	mutated := append([]core.Message(nil), validMsgs...)
	mutated[1] = user("different parent turn")
	if forked, ok := live.ForkConversationAtBoundary(parentState, mutated); ok || forked != nil {
		t.Fatal("expected refusal for mismatched transcript prefix")
	}

	// Non-ACP state.
	if forked, ok := live.ForkConversationAtBoundary([]byte(`{"format":"legacy","sessionID":"s1","messagesSent":2}`), validMsgs); ok || forked != nil {
		t.Fatal("expected refusal for non-ACP state")
	}

	// Parent advances after state capture: boundary state is now stale.
	turn2 := request("parent turn")
	turn2.Messages = append(turn2.Messages, core.AssistantText("fixture answer"), user("parent turn 2"))
	if _, err := drain(t, live, turn2, ""); err != nil {
		t.Fatal(err)
	}
	if forked, ok := live.ForkConversationAtBoundary(parentState, validMsgs); ok || forked != nil {
		t.Fatal("expected refusal after parent advanced past captured state")
	}
}

func TestBoundaryForkUnsupportedCapabilityFailsClosedUnderRequireFork(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	sideReq := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("side q")),
	}
	forkedRaw, ok := live.ForkConversationAtBoundary(parentState, sideReq.Messages)
	if !ok {
		t.Fatal("expected boundary fork candidate")
	}
	forked := forkedRaw.(*Provider)
	defer forked.Close()

	var initResp map[string]any
	if err := json.Unmarshal(initializeFixture, &initResp); err != nil {
		t.Fatal(err)
	}
	caps := initResp["agentCapabilities"].(map[string]any)
	sessCaps := caps["sessionCapabilities"].(map[string]any)
	delete(sessCaps, "fork")
	scripted(t, map[string]any{
		"initialize": []any{map[string]any{"result": initResp}},
	})
	if _, err := drain(t, forked, sideReq, ""); !errors.Is(err, core.ErrHelperForkUnavailable) {
		t.Fatalf("expected ErrHelperForkUnavailable, got %v", err)
	}
	// Once a live provider initializes without fork support, forkCap refuses upfront.
	liveNoFork := fixtureProvider(t)
	scripted(t, map[string]any{
		"initialize": []any{map[string]any{"result": initResp}},
	})
	if _, err := drain(t, liveNoFork, turn1, ""); err != nil {
		t.Fatal(err)
	}
	noForkState, _ := liveNoFork.ExportProviderState()
	if f, ok := liveNoFork.ForkConversationAtBoundary(noForkState, sideReq.Messages); ok || f != nil {
		t.Fatal("expected live provider without fork capability to refuse upfront via forkCap")
	}
}

func TestTipForkRetryReverifiesParentAndFallsBackOnPersistentForkError(t *testing.T) {
	parent := fixtureProvider(t)
	turn1 := request("parent turn one")
	if _, err := drain(t, parent, turn1, ""); err != nil {
		t.Fatal(err)
	}
	copiedState, _ := parent.ExportProviderState()

	// Case 1: Persistent non-"not found" error on non-requireFork tip branch falls back to session/new + replay.
	child1, err := New(parent.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	child1.command = parent.command
	child1.auxiliary = parent.auxiliary
	child1.timers = parent.timers
	t.Cleanup(func() { _ = child1.Close() })
	if err := child1.ImportProviderState(copiedState); err != nil {
		t.Fatal(err)
	}
	scripted(t, map[string]any{
		"session/fork": []any{map[string]any{"error": map[string]any{"code": -32001, "message": "internal fork failure"}}},
	})
	childReq := core.Request{
		SessionID:  "child-persistent-err",
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("child question")),
	}
	if _, err := drain(t, child1, childReq, ""); err != nil {
		t.Fatalf("expected non-requireFork fallback to replay, got %v", err)
	}
	prompts := loggedMethodParams(t, "session/prompt")
	if !strings.Contains(prompts[len(prompts)-1], "parent turn one") || !strings.Contains(prompts[len(prompts)-1], "child question") {
		t.Fatalf("fallback did not replay transcript: %s", prompts[len(prompts)-1])
	}

	// Case 2: First fork attempt fails before session/fork (cancelled ctx), parent then advances,
	// child retries -> must re-verify parent manifest and replay instead of forking post-branch turns.
	child2, err := New(parent.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	child2.command = parent.command
	child2.auxiliary = parent.auxiliary
	child2.timers = parent.timers
	t.Cleanup(func() { _ = child2.Close() })
	if err := child2.ImportProviderState(copiedState); err != nil {
		t.Fatal(err)
	}
	scripted(t, map[string]any{
		"initialize": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "transient init error"}}},
	})
	childReq2 := core.Request{
		SessionID:  "child-retry-after-parent-moves",
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("child turn after retry")),
	}
	if _, err := drain(t, child2, childReq2, ""); err == nil {
		t.Fatal("expected transient init failure on first attempt")
	}
	// Parent advances before child retries!
	scripted(t, map[string]any{})
	turn2 := request("parent turn one")
	turn2.Messages = append(turn2.Messages, core.AssistantText("fixture answer"), user("PARENT_POST_BRANCH_TURN"))
	if _, err := drain(t, parent, turn2, ""); err != nil {
		t.Fatal(err)
	}
	forksBefore := strings.Count(logText(t), `"method":"session/fork"`)
	if _, err := drain(t, child2, childReq2, ""); err != nil {
		t.Fatalf("child retry failed: %v", err)
	}
	if forksAfter := strings.Count(logText(t), `"method":"session/fork"`); forksAfter != forksBefore {
		t.Fatalf("retried child called session/fork after parent advanced (%d -> %d)", forksBefore, forksAfter)
	}
}

func TestForkRejectsParentSessionIDCollision(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	parentSessionID := live.state.SessionID
	sideReq := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("side q")),
	}
	forkedRaw, ok := live.ForkConversationAtBoundary(parentState, sideReq.Messages)
	if !ok {
		t.Fatal("expected boundary fork")
	}
	forked := forkedRaw.(*Provider)
	defer forked.Close()

	scripted(t, map[string]any{
		"session/fork": []any{map[string]any{"result": map[string]string{"sessionId": parentSessionID}}},
	})
	if _, err := drain(t, forked, sideReq, ""); err == nil || !strings.Contains(err.Error(), "invalid fork ID") {
		t.Fatalf("expected invalid fork ID error when fork returns parent session ID, got %v", err)
	}
}

func TestTemporaryHelperForkWithSessionIDStaysOwnerlessAndCleansUp(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent work")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	forkedRaw, ok := live.ForkHelperConversation()
	if !ok {
		t.Fatal("expected ForkHelperConversation to succeed")
	}
	forked := forkedRaw.(*Provider)
	handoverReq := core.Request{
		SessionID:  turn1.SessionID, // non-empty parent SessionID
		WorkingDir: turn1.WorkingDir,
		Messages:   []core.Message{user("handover summary")},
	}
	if _, err := drain(t, forked, handoverReq, ""); err != nil {
		t.Fatal(err)
	}
	forkDir := forked.state.SessionDir
	if forked.state.Owner != "" {
		t.Fatalf("temporary helper fork recorded Owner = %q, want empty", forked.state.Owner)
	}
	if err := forked.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(forkDir); !os.IsNotExist(err) {
		t.Fatalf("temporary helper dir was not removed when req carried SessionID: %v", err)
	}
}

func TestBoundaryForkConcurrentWithLiveCloseHasNoRace(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	validMsgs := append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("side q"))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			if forked, ok := live.ForkConversationAtBoundary(parentState, validMsgs); ok && forked != nil {
				_ = forked.(*Provider).Close()
			}
			if forked, ok := live.ForkHelperConversation(); ok && forked != nil {
				_ = forked.(*Provider).Close()
			}
		}
	}()
	_ = live.Close()
	<-done
}

func TestNoToolsForkCancelsOnlyWhenNativeToolActuallyExecutes(t *testing.T) {
	p := fixtureProvider(t)
	p.noTools = true
	active := &turn{
		req:          core.Request{},
		sessionID:    "s1",
		cancelSignal: make(chan struct{}, 1),
	}
	// A proposed tool_call before permission rejection must not prematurely abort.
	events, cancelNative, _ := p.updateTurn(active, sessionUpdate{
		Kind:       "tool_call",
		ToolCallID: "native-1",
		Name:       "run_command",
		RawInput:   json.RawMessage(`{"cmd":"ls"}`),
	})
	if cancelNative || active.toolViolation || len(events) != 0 {
		t.Fatalf("proposed tool_call aborted prematurely: cancel=%v violation=%v events=%#v",
			cancelNative, active.toolViolation, events)
	}
	// A tool_call_update reaching in_progress in noTools mode MUST cancel and flag toolViolation.
	events, cancelNative, _ = p.updateTurn(active, sessionUpdate{
		Kind:       "tool_call_update",
		ToolCallID: "native-1",
		Status:     "in_progress",
	})
	if !cancelNative || !active.toolViolation || !active.inlineCancelled || !active.dirtyBoundary || len(events) != 0 {
		t.Fatalf("executing native tool did not trigger toolViolation abort: cancel=%v violation=%v inline=%v dirty=%v events=%#v",
			cancelNative, active.toolViolation, active.inlineCancelled, active.dirtyBoundary, events)
	}
}

func TestBoundaryForkRequireForkFailsClosedWhenParentMissing(t *testing.T) {
	live := fixtureProvider(t)
	turn1 := request("parent turn")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	parentState, _ := live.ExportProviderState()
	sideReq := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("side q")),
	}
	forkedRaw, ok := live.ForkConversationAtBoundary(parentState, sideReq.Messages)
	if !ok {
		t.Fatal("expected boundary fork")
	}
	forked := forkedRaw.(*Provider)
	defer forked.Close()

	scripted(t, map[string]any{
		"session/fork": []any{map[string]any{"error": map[string]any{"code": -32000, "message": "Conversation not found: gone"}}},
	})
	if _, err := drain(t, forked, sideReq, ""); err == nil {
		t.Fatal("expected requireFork error when parent disappears instead of silent replay")
	}
	if strings.Count(logText(t), `"method":"session/new"`) != 1 {
		t.Fatalf("requireFork unexpectedly fell back to session/new:\n%s", logText(t))
	}
}

func TestForkHelperConversationSuffixOnlyHandover(t *testing.T) {
	live := fixtureProvider(t)
	if forked, ok := live.ForkHelperConversation(); ok || forked != nil {
		t.Fatal("fresh provider should not fork")
	}
	turn1 := request("parent work")
	if _, err := drain(t, live, turn1, ""); err != nil {
		t.Fatal(err)
	}
	forkedRaw, ok := live.ForkHelperConversation()
	if !ok {
		t.Fatal("expected ForkHelperConversation to succeed")
	}
	forked := forkedRaw.(*Provider)
	defer forked.Close()

	handoverReq := core.Request{
		WorkingDir: turn1.WorkingDir,
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "Handover instructions"}}},
			user("Summarize the conversation for handover."),
		},
	}
	if _, err := drain(t, forked, handoverReq, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(logText(t), `"method":"session/fork"`); got != 1 {
		t.Fatalf("session/fork count = %d, want 1", got)
	}
	prompts := loggedMethodParams(t, "session/prompt")
	if len(prompts) != 2 || !strings.Contains(prompts[1], "Summarize the conversation for handover.") {
		t.Fatalf("handover prompt unexpected: %v", prompts)
	}
}

func TestTipForkFailsClosedToReplayWhenParentAdvances(t *testing.T) {
	parent := fixtureProvider(t)
	turn1 := request("turn one")
	if _, err := drain(t, parent, turn1, ""); err != nil {
		t.Fatal(err)
	}
	copiedState, ok := parent.ExportProviderState()
	if !ok {
		t.Fatal("expected parent state")
	}

	// Parent moves on to turn 2 after child was branched.
	turn2 := request("turn one")
	turn2.Messages = append(turn2.Messages, core.AssistantText("fixture answer"), user("PARENT_TURN_TWO_SECRET"))
	if _, err := drain(t, parent, turn2, ""); err != nil {
		t.Fatal(err)
	}

	// Child imports the pre-turn-2 state and runs under a new owner ID.
	child, err := New(parent.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	child.command = parent.command
	child.auxiliary = parent.auxiliary
	child.timers = parent.timers
	t.Cleanup(func() { _ = child.Close() })
	if err := child.ImportProviderState(copiedState); err != nil {
		t.Fatal(err)
	}

	childReq := core.Request{
		SessionID:  "child-session",
		WorkingDir: turn1.WorkingDir,
		Messages:   append(append([]core.Message(nil), turn1.Messages...), core.AssistantText("fixture answer"), user("child turn")),
	}
	if _, err := drain(t, child, childReq, ""); err != nil {
		t.Fatal(err)
	}
	log := logText(t)
	if strings.Contains(log, `"method":"session/fork"`) {
		t.Fatalf("stale parent fork should not call session/fork:\n%s", log)
	}
	prompts := loggedMethodParams(t, "session/prompt")
	lastPrompt := prompts[len(prompts)-1]
	if !strings.Contains(lastPrompt, "turn one") || !strings.Contains(lastPrompt, "child turn") {
		t.Fatalf("stale parent fallback did not replay child transcript: %s", lastPrompt)
	}
}

func TestTranscriptIDExcludesSystemAndMatchesLegacy(t *testing.T) {
	msgs := []core.Message{
		{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system v1"}}},
		user("hello"),
	}
	newDigest := transcriptID(msgs)
	legacyDigest := transcriptIDEncoded(msgs, true)
	if newDigest == legacyDigest {
		t.Fatal("expected new digest to differ from legacy system-including digest")
	}
	changedSystem := []core.Message{
		{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "system v2"}}},
		user("hello"),
	}
	if !transcriptIDMatches(changedSystem, 2, newDigest) {
		t.Fatal("system prompt change broke new transcriptID")
	}
	if !transcriptIDMatches(msgs, 2, legacyDigest) {
		t.Fatal("legacy transcriptID failed backward-compatible match")
	}
}

func TestHelperPromptByteBudget(t *testing.T) {
	p := fixtureProvider(t)
	if got := p.HelperPromptByteBudget(); got != promptBudget {
		t.Fatalf("HelperPromptByteBudget() = %d, want %d", got, promptBudget)
	}
}

func loggedMethodParams(t *testing.T, method string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(logText(t)), "\n") {
		if line == "" {
			continue
		}
		var entry struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Method == method {
			out = append(out, string(entry.Params))
		}
	}
	return out
}
