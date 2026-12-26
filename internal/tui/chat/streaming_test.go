package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/runboundary"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tooldiscovery"
	"github.com/term-llm/term-llm/internal/tools/sessionrecall"
	"github.com/term-llm/term-llm/internal/ui"
)

type blockingChatRunner struct {
	started chan struct{}
	release chan struct{}
}

func (r *blockingChatRunner) Run(ctx context.Context, req runpkg.Request, sink runpkg.EventSink) (runpkg.Result, error) {
	close(r.started)
	<-r.release
	return runpkg.Result{}, nil
}

type capturingChatRunner struct {
	requests chan runpkg.Request
}

func (r *capturingChatRunner) Run(ctx context.Context, req runpkg.Request, sink runpkg.EventSink) (runpkg.Result, error) {
	select {
	case r.requests <- req:
		return runpkg.Result{}, nil
	case <-ctx.Done():
		return runpkg.Result{}, ctx.Err()
	}
}

type steeringTestTool struct{}

type updateMessageFailStore struct {
	*mockStore
	err error
}

func (s *updateMessageFailStore) UpdateMessage(context.Context, string, *session.Message) error {
	return s.err
}

func (s *updateMessageFailStore) GetMessages(ctx context.Context, sessionID string, limit, offset int) ([]session.Message, error) {
	msgs, err := s.mockStore.GetMessages(ctx, sessionID, limit, offset)
	if err != nil {
		return nil, err
	}
	return append([]session.Message(nil), msgs...), nil
}

func TestInlineCompletionDefersImmediateSendUntilScrollbackRendered(t *testing.T) {
	m := newTestChatModel(false)
	m.store = nil
	m.streaming = true
	m.currentResponse.WriteString("final answer")
	m.tracker.AddTextSegment("final answer", m.width)

	updated, completionCmd := m.Update(streamEventMsg{
		event:      ui.DoneEvent(0),
		generation: m.streamGeneration,
	})
	m = updated.(*Model)
	if completionCmd == nil || !m.inlineCompletionPending {
		t.Fatalf("stream completion did not establish scrollback barrier: cmd=%v pending=%v", completionCmd != nil, m.inlineCompletionPending)
	}

	m.setTextareaValue("next question")
	updated, sendCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(*Model)
	if sendCmd != nil {
		t.Fatal("send command escaped before completed response reached scrollback")
	}
	if m.streaming || m.inlineCompletionPendingKey == nil {
		t.Fatalf("next turn intent was not deferred: streaming=%v pendingKey=%v", m.streaming, m.inlineCompletionPendingKey != nil)
	}
	if got := m.textarea.Value(); got != "next question" {
		t.Fatalf("composer changed before scrollback acknowledgement: %q", got)
	}
	updated, repeatedCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(*Model)
	if repeatedCmd != nil || m.inlineCompletionPendingKey == nil {
		t.Fatalf("repeated Enter escaped or dropped deferred intent: cmd=%v pendingKey=%v", repeatedCmd != nil, m.inlineCompletionPendingKey != nil)
	}

	updated, releasedCmd := m.Update(inlineCompletionRenderedMsg{})
	m = updated.(*Model)
	if releasedCmd == nil || !m.streaming {
		t.Fatalf("scrollback acknowledgement did not start deferred send: cmd=%v streaming=%v", releasedCmd != nil, m.streaming)
	}
	if m.inlineCompletionPending || m.inlineCompletionPendingKey != nil {
		t.Fatalf("scrollback barrier was not cleared: pending=%v pendingKey=%v", m.inlineCompletionPending, m.inlineCompletionPendingKey != nil)
	}
}

func TestInlineCompletionPendingSendCanBeCancelled(t *testing.T) {
	m := newTestChatModel(false)
	m.inlineCompletionPending = true
	m.setTextareaValue("keep this draft")

	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(*Model)
	if m.inlineCompletionPendingKey == nil {
		t.Fatal("send intent was not captured")
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = updated.(*Model)
	if m.inlineCompletionPendingKey != nil || m.streaming {
		t.Fatalf("pending send was not cancelled: pendingKey=%v streaming=%v", m.inlineCompletionPendingKey != nil, m.streaming)
	}
	if got := m.textarea.Value(); got != "keep this draft" {
		t.Fatalf("cancelled draft = %q, want preserved", got)
	}

	updated, releasedCmd := m.Update(inlineCompletionRenderedMsg{})
	m = updated.(*Model)
	if releasedCmd != nil || m.streaming {
		t.Fatalf("acknowledgement released cancelled send: cmd=%v streaming=%v", releasedCmd != nil, m.streaming)
	}
}

func TestInlineStreamErrorDefersSendUntilPartialOutputRendered(t *testing.T) {
	m := newTestChatModel(false)
	m.store = nil
	m.streaming = true
	m.currentResponse.WriteString("partial answer")
	m.tracker.AddTextSegment("partial answer", m.width)

	updated, errorCmd := m.Update(streamEventMsg{
		event:      ui.ErrorEvent(errors.New("provider failed")),
		generation: m.streamGeneration,
	})
	m = updated.(*Model)
	if errorCmd == nil || !m.inlineCompletionPending {
		t.Fatalf("stream error did not establish scrollback barrier: cmd=%v pending=%v", errorCmd != nil, m.inlineCompletionPending)
	}

	m.setTextareaValue("retry question")
	updated, sendCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(*Model)
	if sendCmd != nil || m.inlineCompletionPendingKey == nil || m.streaming {
		t.Fatalf("send escaped error barrier: cmd=%v pendingKey=%v streaming=%v", sendCmd != nil, m.inlineCompletionPendingKey != nil, m.streaming)
	}
}

func TestCompactionBoundaryAppliesAtResumePhaseBarrier(t *testing.T) {
	m := newTestChatModel(false)
	m.store = nil
	m.sess.ID = "compaction-update"
	m.engine.SetContextEstimateBaseline(17_500, 3)
	messages := []session.Message{
		{Role: core.RoleUser, TextContent: "before", Sequence: 0},
		{Role: core.RoleUser, TextContent: "[Context Compaction]\nsummary", Sequence: 1},
	}
	refreshed := *m.sess
	refreshed.CompactionSeq = 1
	refreshed.CompactionCount = 1
	m.currentResponse.WriteString("pre-boundary text")
	m.tracker.AddTextSegment("pre-boundary text", m.width)

	m.queueCompactionForUI(compactionAppliedMsg{
		generation:  m.streamGeneration,
		sessionID:   m.sess.ID,
		messages:    messages,
		activeStart: 1,
		refreshed:   &refreshed,
		model:       "compact-model",
		usage:       core.Usage{InputTokens: 20, OutputTokens: 5},
	})
	if m.compactionIdx != 0 {
		t.Fatalf("boundary applied before ordered resume phase: %d", m.compactionIdx)
	}

	updated, cmd := m.Update(streamEventMsg{
		event:      ui.PhaseEvent(engine.PhaseCompactingResumeTask),
		generation: m.streamGeneration,
	})
	if cmd == nil {
		t.Fatal("resume phase did not schedule the next stream listener")
	}
	rm := updated.(*Model)
	if rm.compactionIdx != 1 || len(rm.messages) != 2 || rm.messages[1].Sequence != 1 {
		t.Fatalf("compaction boundary state not applied: idx=%d messages=%#v", rm.compactionIdx, rm.messages)
	}
	if rm.sess.CompactionSeq != 1 || rm.sess.CompactionCount != 1 {
		t.Fatalf("refreshed session not applied: %+v", rm.sess)
	}
	if total, count := rm.engine.ContextEstimateBaseline(); total != 0 || count != 0 {
		t.Fatalf("context baseline = (%d, %d), want cleared", total, count)
	}
	if rm.stats.CompactionLLMCallCount != 1 {
		t.Fatalf("compaction usage count = %d, want 1", rm.stats.CompactionLLMCallCount)
	}
	if rm.currentResponse.Len() != 0 || len(rm.tracker.CompletedSegments()) != 0 {
		t.Fatalf("pre-boundary live presentation survived compaction: response=%q segments=%#v", rm.currentResponse.String(), rm.tracker.CompletedSegments())
	}
}

func TestPendingCompactionForStaleSessionIsDiscarded(t *testing.T) {
	m := newTestChatModel(false)
	m.sess.ID = "current"
	original := append([]session.Message(nil), m.messages...)
	m.queueCompactionForUI(compactionAppliedMsg{
		generation:  m.streamGeneration,
		sessionID:   "stale",
		messages:    []session.Message{{Role: core.RoleUser, TextContent: "wrong session"}},
		activeStart: 1,
	})

	m.applyAllPendingCompactionsToUI(m.streamGeneration)
	if m.compactionIdx != 0 || len(m.messages) != len(original) {
		t.Fatalf("stale compaction mutated current session: idx=%d messages=%#v", m.compactionIdx, m.messages)
	}
	m.compactionApplyMu.Lock()
	pending := len(m.pendingCompactionApplies)
	m.compactionApplyMu.Unlock()
	if pending != 0 {
		t.Fatalf("stale compactions remained pending: %d", pending)
	}
}

func TestQueuedCompactionsApplyInFIFOOrder(t *testing.T) {
	m := newTestChatModel(false)
	generation := m.streamGeneration
	m.queueCompactionForUI(compactionAppliedMsg{generation: generation, messages: []session.Message{{TextContent: "first"}}, activeStart: 1})
	m.queueCompactionForUI(compactionAppliedMsg{generation: generation, messages: []session.Message{{TextContent: "first"}, {TextContent: "second"}}, activeStart: 2})

	m.applyNextPendingCompactionToUI(generation)
	if m.compactionIdx != 1 || len(m.messages) != 1 {
		t.Fatalf("first boundary = idx %d, messages %#v", m.compactionIdx, m.messages)
	}
	m.applyNextPendingCompactionToUI(generation)
	if m.compactionIdx != 2 || len(m.messages) != 2 {
		t.Fatalf("second boundary = idx %d, messages %#v", m.compactionIdx, m.messages)
	}
}

func TestTerminalEventsApplyAllCompactionsForCurrentGeneration(t *testing.T) {
	tests := []struct {
		name  string
		event ui.StreamEvent
	}{
		{name: "done", event: ui.DoneEvent(0)},
		{name: "error", event: ui.ErrorEvent(errors.New("provider failed after compaction"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestChatModel(false)
			m.store = nil
			m.streaming = true
			m.streamGeneration = 2
			m.queueCompactionForUI(compactionAppliedMsg{generation: 1, messages: []session.Message{{TextContent: "stale"}}, activeStart: 9})
			m.queueCompactionForUI(compactionAppliedMsg{generation: 2, messages: []session.Message{{TextContent: "current"}}, activeStart: 1})

			_, _ = m.Update(streamEventMsg{event: tt.event, generation: 2})
			if m.compactionIdx != 1 || len(m.messages) != 1 || m.messages[0].TextContent != "current" {
				t.Fatalf("terminal apply used wrong generation: idx=%d messages=%#v", m.compactionIdx, m.messages)
			}
			m.compactionApplyMu.Lock()
			pending := len(m.pendingCompactionApplies)
			m.compactionApplyMu.Unlock()
			if pending != 0 {
				t.Fatalf("terminal event left %d compactions pending", pending)
			}
		})
	}
}

func TestPendingAssistantCompaction(t *testing.T) {
	testutil.CheckStreamingCompaction(t, func(store session.Store, sess *session.Session) testutil.StreamingCompactionCallbacks {
		m := newTestChatModel(false)
		m.store, m.sess = store, sess
		snapshot, finish, _ := m.streamPersistenceCallbacks(time.Now())
		return testutil.StreamingCompactionCallbacks{
			Snapshot: snapshot,
			Compact:  m.streamCompactionCallback(sess, m.streamGeneration),
			Finish:   finish,
		}
	})
}

func TestDeferredBoundaryDoesNotClobberPostCompactionStreamingContext(t *testing.T) {
	m := newTestChatModel(false)
	m.store = nil
	m.streaming = true
	m.sess.ID = "stream-context"
	m.streamGeneration = 3
	m.messages = []session.Message{{Role: core.RoleUser, TextContent: "old", Sequence: 0}}
	m.pendingAssistantMsgID = 42
	m.pendingAssistantTextSet = true
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("[Context Compaction]\nsummary")}}

	must.NoErr(t, m.streamCompactionCallback(m.sess, 3)(context.Background(), result), "compaction callback")
	if m.pendingAssistantMsgID != 0 || m.pendingAssistantTextSet {
		t.Fatalf("pre-boundary assistant identity survived callback: id=%d text_set=%v", m.pendingAssistantMsgID, m.pendingAssistantTextSet)
	}
	m.contextEstimateMu.Lock()
	m.streamingContextMessages = append(m.streamingContextMessages, core.AssistantText("post-compaction assistant"))
	m.contextEstimateMu.Unlock()

	m.applyNextPendingCompactionToUI(3)
	if m.sess.CacheRoutingID == "" || m.sess.CacheRoutingID != result.CacheRoutingID {
		t.Fatalf("in-memory cache routing ID = %q, want compaction routing ID %q", m.sess.CacheRoutingID, result.CacheRoutingID)
	}
	contextMessages := m.buildMessagesForContextEstimate()
	if got := core.MessageText(contextMessages[len(contextMessages)-1]); got != "post-compaction assistant" {
		t.Fatalf("deferred boundary clobbered post-compaction context: %#v", contextMessages)
	}
}

func TestOpenTurnResetsBaselineWhenMutatingPrefix(t *testing.T) {
	baseMessages := []session.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hello"}}, TextContent: "hello", Sequence: 0},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "hi"}}, TextContent: "hi", Sequence: 1},
	}

	tests := []struct {
		name  string
		setup func(*Model)
	}{
		{
			name: "system prompt prepended",
			setup: func(m *Model) {
				m.config.Chat.Instructions = "new system instructions"
			},
		},
		{
			name: "developer prompt inserted",
			setup: func(m *Model) {
				m.platformDeveloperMessage = "platform developer instructions"
				m.sess.Origin = session.OriginWeb
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestChatModel(false)
			m.messages = append([]session.Message(nil), baseMessages...)
			m.sess.LastTotalTokens = 100_000
			m.sess.LastMessageCount = len(baseMessages)
			m.engine.SetContextEstimateBaseline(100_000, len(baseMessages))
			tt.setup(m)

			must.NoErr(t, must.ErrOf(m.openTurn(m.newUserTurn([]core.Part{{Type: core.PartText, Text: "next"}}, "next"), "next")))

			if total, count := m.engine.ContextEstimateBaseline(); total != 0 || count != 0 {
				t.Fatalf("ContextEstimateBaseline() = (%d, %d), want (0, 0)", total, count)
			}
			if m.sess.LastTotalTokens != 0 || m.sess.LastMessageCount != 0 {
				t.Fatalf("session context estimate = (%d, %d), want (0, 0)", m.sess.LastTotalTokens, m.sess.LastMessageCount)
			}
		})
	}
}

func TestRunnerStreamDoneWaitsForRunnerAfterCancellation(t *testing.T) {
	m := newTestChatModel(false)
	runner := &blockingChatRunner{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer func() {
		select {
		case <-runner.release:
		default:
			close(runner.release)
		}
	}()
	m.SetRunner(runner)

	cmd := m.startStream("hello")
	cmdDone := make(chan any, 1)
	go func() {
		cmdDone <- cmd()
	}()

	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("runner did not start")
	}

	m.streamCancelFunc()
	select {
	case <-cmdDone:
	case <-time.After(time.Second):
		t.Fatal("stream command did not observe cancellation")
	}

	select {
	case <-m.streamDone:
		t.Fatal("streamDone closed before runner returned")
	case <-time.After(50 * time.Millisecond):
	}

	close(runner.release)
	select {
	case <-m.streamDone:
	case <-time.After(time.Second):
		t.Fatal("streamDone did not close after runner returned")
	}
}

func TestRunnerStreamPropagatesInteractiveMCPSelection(t *testing.T) {
	m := newTestChatModel(false)
	m.setMCPServerSelected("discourse_local", true)
	runner := &capturingChatRunner{requests: make(chan runpkg.Request, 1)}
	m.SetRunner(runner)

	cmdDone := make(chan any, 1)
	go func() {
		cmdDone <- m.startStream("list workflows")()
	}()

	select {
	case req := <-runner.requests:
		if req.MCP != "discourse_local" {
			t.Fatalf("runner request MCP = %q, want interactive selection", req.MCP)
		}
		if req.Engine != m.engine || req.ProviderInstance != m.provider {
			t.Fatal("runner request did not borrow the chat engine/provider")
		}
		if req.Stateful || !req.DisableRuntimePersistence {
			t.Fatalf("runner ownership flags = stateful:%t disableRuntimePersistence:%t", req.Stateful, req.DisableRuntimePersistence)
		}
	case <-time.After(time.Second):
		t.Fatal("runner did not receive request")
	}
	select {
	case <-cmdDone:
	case <-time.After(time.Second):
		t.Fatal("stream command did not finish")
	}
}

func TestRunnerStreamPropagatesSessionWorkingDirectory(t *testing.T) {
	m := newTestChatModel(false)
	worktreeDir := t.TempDir()
	m.sess = &session.Session{
		ID:          "runner-working-dir",
		CWD:         t.TempDir(),
		WorktreeDir: worktreeDir,
	}
	runner := &capturingChatRunner{requests: make(chan runpkg.Request, 1)}
	m.SetRunner(runner)

	cmdDone := make(chan any, 1)
	go func() {
		cmdDone <- m.startStream("hello")()
	}()

	select {
	case req := <-runner.requests:
		if req.Cwd != worktreeDir {
			t.Fatalf("runner request Cwd = %q, want %q", req.Cwd, worktreeDir)
		}
	case <-time.After(time.Second):
		t.Fatal("runner did not receive request")
	}

	select {
	case <-cmdDone:
	case <-time.After(time.Second):
		t.Fatal("stream command did not finish")
	}
}

func TestDirectStreamPropagatesSessionWorkingDirectory(t *testing.T) {
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("done")
	m := newTestChatModel(false)
	m.provider = provider
	m.engine = engine.NewEngine(provider, nil)
	worktreeDir := t.TempDir()
	m.sess = &session.Session{
		ID:          "direct-working-dir",
		CWD:         t.TempDir(),
		WorktreeDir: worktreeDir,
	}

	_ = m.startStream("hello")()
	select {
	case <-m.streamDone:
	case <-time.After(time.Second):
		t.Fatal("stream did not finish")
	}

	if len(provider.Requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(provider.Requests))
	}
	if got := provider.Requests[0].WorkingDir; got != worktreeDir {
		t.Fatalf("provider request WorkingDir = %q, want %q", got, worktreeDir)
	}
}

func TestStatusLineContextEstimateUsesInProgressStreamingSnapshot(t *testing.T) {
	m := newTestChatModel(false)
	m.width = 120
	m.providerName = "openai"
	m.modelName = "gpt-5"
	m.engine.ConfigureContextManagement(m.provider, m.providerName, m.modelName, false)

	baseMessages := []core.Message{
		core.UserText("hello"),
		core.AssistantText("hi"),
	}
	m.engine.SetContextEstimateBaseline(1000, len(baseMessages))
	m.messages = []session.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hello"}}, TextContent: "hello"},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "hi"}}, TextContent: "hi"},
	}

	baseline := m.engine.EstimateTokens(m.buildMessagesForContextEstimate())
	if baseline != 1000 {
		t.Fatalf("baseline estimate = %d, want 1000", baseline)
	}

	largeToolResult := core.ToolResultMessage("call-1", "read_file", strings.Repeat("tool output ", 1200), nil)
	m.streaming = true
	m.setStreamingContextMessages(append(baseMessages, largeToolResult))

	inProgress := m.engine.EstimateTokens(m.buildMessagesForContextEstimate())
	if inProgress <= baseline {
		t.Fatalf("in-progress estimate = %d, want > baseline %d", inProgress, baseline)
	}

	status := ui.StripANSI(m.renderStatusLine())
	wantUsage := "~" + llm.FormatTokenCount(inProgress) + "/" + llm.FormatTokenCount(m.engine.InputLimit())
	if !strings.Contains(status, wantUsage) {
		t.Fatalf("status line %q does not contain updated usage %q", status, wantUsage)
	}
}

func TestEstimateContextTokensCached_InvalidatesOnStreamingSnapshotChanges(t *testing.T) {
	m := newTestChatModel(false)
	m.engine.SetContextTracking(200_000)
	m.streaming = true
	m.setStreamingContextMessages([]core.Message{core.UserText("hello")})

	baseline := m.estimateContextTokensCached()
	if baseline <= 0 {
		t.Fatalf("baseline cached estimate = %d, want > 0", baseline)
	}
	if !m.contextEstimateCachedValid {
		t.Fatal("expected streaming estimate to populate cache")
	}
	version := m.contextEstimateVersion

	m.updateStreamingContextAssistant(core.AssistantText(strings.Repeat("expanding snapshot ", 1500)))
	if m.contextEstimateCachedValid {
		t.Fatal("expected streaming snapshot update to invalidate cached estimate")
	}
	if m.contextEstimateVersion <= version {
		t.Fatalf("context estimate version = %d, want > %d after streaming snapshot update", m.contextEstimateVersion, version)
	}

	updated := m.estimateContextTokensCached()
	if updated <= baseline {
		t.Fatalf("updated cached estimate = %d, want > baseline %d", updated, baseline)
	}
	if !m.contextEstimateCachedValid {
		t.Fatal("expected updated streaming estimate to repopulate cache")
	}
}

func TestEstimateContextTokensCached_InvalidatesOnHistoryChanges(t *testing.T) {
	m := newTestChatModel(false)
	m.engine.SetContextTracking(200_000)
	m.messages = []session.Message{{
		Role:        core.RoleUser,
		TextContent: "hello",
		Parts:       []core.Part{{Type: core.PartText, Text: "hello"}},
	}}
	m.invalidateHistoryCache()

	baseline := m.estimateContextTokensCached()
	if baseline <= 0 {
		t.Fatalf("baseline cached estimate = %d, want > 0", baseline)
	}
	if !m.contextEstimateCachedValid {
		t.Fatal("expected idle estimate to populate cache")
	}
	version := m.contextEstimateVersion

	bigger := strings.Repeat("history growth ", 1200)
	m.messages = append(m.messages, session.Message{
		Role:        core.RoleAssistant,
		TextContent: bigger,
		Parts:       []core.Part{{Type: core.PartText, Text: bigger}},
	})
	m.invalidateHistoryCache()
	if m.contextEstimateCachedValid {
		t.Fatal("expected history invalidation to clear cached estimate")
	}
	if m.contextEstimateVersion <= version {
		t.Fatalf("context estimate version = %d, want > %d after history change", m.contextEstimateVersion, version)
	}

	updated := m.estimateContextTokensCached()
	if updated <= baseline {
		t.Fatalf("updated cached estimate = %d, want > baseline %d", updated, baseline)
	}
	if !m.contextEstimateCachedValid {
		t.Fatal("expected updated idle estimate to repopulate cache")
	}
}

func TestStreamingContextCallbacksUpdateEstimateSnapshotWithoutMutatingMessages(t *testing.T) {
	m := newTestChatModel(false)
	m.messages = []session.Message{{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "base"}}, TextContent: "base"}}
	baseMessages := []core.Message{core.UserText("base")}
	m.streaming = true
	m.setStreamingContextMessages(baseMessages)

	m.updateStreamingContextAssistant(core.AssistantText("I'll inspect that."))
	m.updateStreamingContextAssistant(core.AssistantText("I'll inspect that now."))
	m.appendStreamingContextTurnMessages([]core.Message{
		core.AssistantText("I'll inspect that now."),
		core.ToolResultMessage("call-1", "read_file", "file contents", nil),
	})

	got := m.buildMessagesForContextEstimate()
	if len(got) != 3 {
		t.Fatalf("context estimate message count = %d, want 3", len(got))
	}
	if got[1].Role != core.RoleAssistant || got[2].Role != core.RoleTool {
		t.Fatalf("context estimate roles = %v, %v; want assistant, tool", got[1].Role, got[2].Role)
	}
	if len(m.messages) != 1 {
		t.Fatalf("m.messages was mutated; len = %d, want 1", len(m.messages))
	}
}

func TestModelSwapPhaseEventUpdatesStreamingStatus(t *testing.T) {
	m := newTestChatModel(false)
	m.streaming = true
	m.phase = "Thinking"

	updated, _ := m.Update(streamEventMsg{event: ui.PhaseEvent("Switching model: old → new; trying existing context…")})
	got := updated.(*Model)
	if got.phase != "Switching model: old → new; trying existing context…" {
		t.Fatalf("phase = %q, want model-swap progress", got.phase)
	}
	got.width = 120
	status := ui.StripANSI(got.renderStatusLine())
	if !strings.Contains(status, "Switching model") {
		t.Fatalf("rendered streaming status %q does not include model-swap phase", status)
	}
}

func (t *steeringTestTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "noop_tool",
		Description: "does nothing",
		Schema:      map[string]any{"type": "object"},
	}
}

func (t *steeringTestTool) Execute(_ context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}

func (t *steeringTestTool) Preview(_ json.RawMessage) string { return "" }

// TestSteeringDuringToolTurnDoesNotDoublePersist verifies that when a user
// steers mid-turn, the steering is persisted exactly once. The engine
// fires turnCallback with the steering AND a separate EventSteering
// event; the TUI's turn callback must skip RoleUser messages so the
// ui.StreamEventSteering handler (simulated here) is the sole owner of
// steering persistence. Covers both sync-tool/MCP and async-tool paths
// since both paths emit steering via the same two mechanisms.
func TestSteeringDuringToolTurnDoesNotDoublePersist(t *testing.T) {
	provider := mockprovider.NewMockProvider("mock").
		AddToolCall("call-1", "noop_tool", map[string]any{}).
		AddTextResponse("done")

	tool := &steeringTestTool{}
	registry := engine.NewToolRegistry()
	registry.Register(tool)
	eng := engine.NewEngine(provider, registry)

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err, "NewStore")
	defer store.Close()

	sess := &session.Session{ID: "steer-dedup", CreatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")

	m := newTestChatModel(false)
	m.engine = eng
	m.store = store
	m.sess = sess

	assistantSnapshot, responseCompleted, turnCompleted := m.streamPersistenceCallbacks(time.Now())
	m.engine.SetAssistantSnapshotCallback(assistantSnapshot)
	m.engine.SetResponseCompletedCallback(responseCompleted)
	m.engine.SetTurnCompletedCallback(turnCompleted)
	t.Cleanup(m.clearStreamCallbacks)

	eng.QueueSteering(engine.QueuedSteering{Message: core.UserText("reconsider this")})

	stream, err := eng.Stream(context.Background(), core.Request{
		Messages:   []core.Message{core.UserText("run tool")},
		Tools:      []core.ToolSpec{tool.Spec()},
		ToolChoice: core.ToolChoice{Mode: core.ToolChoiceAuto},
		MaxTurns:   3,
	})
	must.NoErr(t, err, "Stream")
	defer stream.Close()

	sawSteering := false
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "Recv")
		if ev.Type == core.EventSteering {
			sawSteering = true
			userMsg := &session.Message{
				SessionID:   sess.ID,
				Role:        core.RoleUser,
				Parts:       []core.Part{{Type: core.PartText, Text: ev.Text}},
				TextContent: ev.Text,
				CreatedAt:   time.Now(),
				Sequence:    -1,
			}
			must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "UI handler AddMessage")
		}
	}
	if !sawSteering {
		t.Fatal("expected EventSteering to fire")
	}

	// Close joins the engine's producer, including its synchronous persistence
	// callbacks; a sleep cannot provide a stronger settlement guarantee.
	must.NoErr(t, stream.Close(), "Close")

	msgs, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")

	userRows := 0
	var userTexts []string
	for _, msg := range msgs {
		if msg.Role == core.RoleUser {
			userRows++
			userTexts = append(userTexts, msg.TextContent)
		}
	}
	if userRows != 1 {
		t.Fatalf("user row count = %d, want 1 (steering must not double-persist); texts: %v", userRows, userTexts)
	}
	if userTexts[0] != "reconsider this" {
		t.Fatalf("persisted user text = %q, want %q", userTexts[0], "reconsider this")
	}
}

func TestListenForStreamEventsSync_CancelledClosedStreamUsesInterruptedCleanup(t *testing.T) {
	store := &mockStore{}
	sess := &session.Session{ID: "stream-cancel-closed", CreatedAt: time.Now()}
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "AddMessage(user)")

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	m.messages = []session.Message{*userMsg}
	m.streaming = true
	m.setStreamCancelRequested(true)
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.pendingAssistantSnapshot = core.AssistantText("partial answer")
	m.pendingAssistantSnapshotSet = true
	m.width = 80

	closed := make(chan ui.StreamEvent)
	close(closed)
	m.streamCoalescer = &streamEventCoalescer{ch: closed}

	m.streamGeneration = 1
	msg := m.listenForStreamEventsSync(m.streamGeneration)
	ev, ok := msg.(streamEventMsg)
	if !ok {
		t.Fatalf("listenForStreamEventsSync returned %T, want streamEventMsg", msg)
	}
	if ev.event.Type != ui.StreamEventError || !errors.Is(ev.event.Err, context.Canceled) {
		t.Fatalf("listenForStreamEventsSync event = %#v, want canceled error", ev.event)
	}

	_, _ = m.Update(msg)

	if len(m.messages) != 2 {
		t.Fatalf("in-memory message count = %d, want 2", len(m.messages))
	}
	if got := m.messages[1].TextContent; got != "partial answer" {
		t.Fatalf("in-memory assistant text = %q, want %q", got, "partial answer")
	}
	if len(store.statusUpdates) == 0 {
		t.Fatal("expected interrupted status update")
	}
	last := store.statusUpdates[len(store.statusUpdates)-1]
	if last.status != session.StatusInterrupted {
		t.Fatalf("final status = %q, want %q", last.status, session.StatusInterrupted)
	}
	if m.isStreamCancelRequested() {
		t.Fatal("expected cancellation flag to clear after interrupted cleanup")
	}
}

func TestUpdate_StreamErrorSalvagesPartialAssistantReply(t *testing.T) {
	store := sessiontest.New(t)

	sess := &session.Session{ID: "stream-error-salvage", CreatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "AddMessage(user)")

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	m.messages = []session.Message{*userMsg}
	m.streaming = true
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.width = 80
	m.currentResponse.WriteString("partial answer")
	m.tracker.AddTextSegment("partial answer", m.width)

	_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(context.Canceled)})

	if len(m.messages) != 2 {
		t.Fatalf("in-memory message count = %d, want 2", len(m.messages))
	}
	if got := m.messages[1].TextContent; got != "partial answer" {
		t.Fatalf("in-memory assistant text = %q, want %q", got, "partial answer")
	}

	persisted, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(persisted) != 2 {
		t.Fatalf("persisted message count = %d, want 2", len(persisted))
	}
	if persisted[1].Role != core.RoleAssistant || persisted[1].TextContent != "partial answer" {
		t.Fatalf("persisted assistant = (%s, %q), want (%s, %q)", persisted[1].Role, persisted[1].TextContent, core.RoleAssistant, "partial answer")
	}
	if m.messages[1].ID != persisted[1].ID {
		t.Fatalf("in-memory assistant ID = %d, want persisted ID %d", m.messages[1].ID, persisted[1].ID)
	}
}

func TestUpdate_StreamErrorUpdatesPendingAssistantFallbackRow(t *testing.T) {
	store := sessiontest.New(t)

	sess := &session.Session{ID: "stream-error-pending", CreatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "AddMessage(user)")
	pendingMsg := session.NewMessage(sess.ID, core.AssistantText("draft"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, pendingMsg), "AddMessage(pending)")
	persisted, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages(before)")
	if len(persisted) != 2 {
		t.Fatalf("precondition persisted message count = %d, want 2", len(persisted))
	}

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	m.messages = []session.Message{persisted[0]}
	m.pendingAssistantMsgID = persisted[1].ID
	m.streaming = true
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.width = 80
	m.currentResponse.WriteString("updated partial")
	m.tracker.AddTextSegment("updated partial", m.width)

	_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(errors.New("boom"))})

	if len(m.messages) != 2 {
		t.Fatalf("in-memory message count = %d, want 2", len(m.messages))
	}
	if got := m.messages[1].TextContent; got != "updated partial" {
		t.Fatalf("in-memory assistant text = %q, want %q", got, "updated partial")
	}

	persisted, err = store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages(after)")
	if len(persisted) != 2 {
		t.Fatalf("persisted message count = %d, want 2 (update existing pending row, not duplicate)", len(persisted))
	}
	if persisted[1].TextContent != "updated partial" {
		t.Fatalf("persisted assistant text = %q, want %q", persisted[1].TextContent, "updated partial")
	}
	if m.messages[1].ID != persisted[1].ID {
		t.Fatalf("in-memory assistant ID = %d, want pending row ID %d", m.messages[1].ID, persisted[1].ID)
	}
}

func TestUpdate_StreamErrorUsesCurrentTurnSnapshotAfterToolTurn(t *testing.T) {
	store := sessiontest.New(t)

	sess := &session.Session{ID: "stream-error-current-turn", CreatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "AddMessage(user)")
	completedAssistant := session.NewMessage(sess.ID, core.AssistantText("first turn"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, completedAssistant), "AddMessage(completed assistant)")
	pendingMsg := session.NewMessage(sess.ID, core.AssistantText("stale second"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, pendingMsg), "AddMessage(pending)")

	persisted, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages(before)")
	if len(persisted) != 3 {
		t.Fatalf("precondition persisted message count = %d, want 3", len(persisted))
	}

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	m.messages = []session.Message{persisted[0], persisted[1]}
	m.pendingAssistantMsgID = persisted[2].ID
	m.pendingAssistantSnapshot = core.AssistantText("second turn partial")
	m.pendingAssistantSnapshotSet = true
	m.completedAssistantTurns = 1
	m.streaming = true
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.width = 80
	// currentResponse is cumulative across the whole stream. Salvage must not use
	// it to overwrite the per-turn pending row after a completed tool turn.
	m.currentResponse.WriteString("first turnsecond turn partial")
	m.tracker.AddTextSegment("first turnsecond turn partial", m.width)

	_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(errors.New("boom"))})

	persisted, err = store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages(after)")
	if len(persisted) != 3 {
		t.Fatalf("persisted message count = %d, want 3", len(persisted))
	}
	if got := persisted[1].TextContent; got != "first turn" {
		t.Fatalf("completed assistant text = %q, want %q", got, "first turn")
	}
	if got := persisted[2].TextContent; got != "second turn partial" {
		t.Fatalf("pending assistant text = %q, want current-turn snapshot", got)
	}
	if strings.Contains(persisted[2].TextContent, persisted[1].TextContent) {
		t.Fatalf("pending assistant duplicated completed turn: %q", persisted[2].TextContent)
	}
	if len(m.messages) != 3 {
		t.Fatalf("in-memory message count = %d, want 3", len(m.messages))
	}
	if m.messages[2].ID != persisted[2].ID {
		t.Fatalf("in-memory assistant ID = %d, want pending row ID %d", m.messages[2].ID, persisted[2].ID)
	}
}

func TestUpdate_StreamErrorReloadsPersistedToolTurnBeforeNextPrompt(t *testing.T) {
	store := sessiontest.New(t)

	sess := &session.Session{ID: "stream-error-reload-tool-turn", CreatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, userMsg), "AddMessage(user)")
	completedAssistant := session.NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Type: core.PartText, Text: "first turn before tool"},
		{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call-1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)}},
	}}, -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, completedAssistant), "AddMessage(completed assistant)")
	toolResult := session.NewMessage(sess.ID, core.ToolResultMessage("call-1", "read_file", "tool output", nil), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, toolResult), "AddMessage(tool result)")
	pendingMsg := session.NewMessage(sess.ID, core.AssistantText("stale second"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, pendingMsg), "AddMessage(pending)")

	persisted, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages(before)")
	if len(persisted) != 4 {
		t.Fatalf("precondition persisted message count = %d, want 4", len(persisted))
	}

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	// During a live stream the callbacks persist turn rows, but m.messages is not
	// normally reloaded until terminal stream handling. Simulate Ctrl-C before Done.
	m.messages = []session.Message{persisted[0]}
	m.pendingAssistantMsgID = persisted[3].ID
	m.pendingAssistantSnapshot = core.AssistantText("second turn partial")
	m.pendingAssistantSnapshotSet = true
	m.completedAssistantTurns = 1
	m.streaming = true
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.width = 80

	_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(context.Canceled)})

	if len(m.messages) != 4 {
		t.Fatalf("in-memory message count after interrupt = %d, want all 4 persisted rows; messages=%#v", len(m.messages), m.messages)
	}
	if got := m.messages[1].TextContent; got != "first turn before tool" {
		t.Fatalf("message[1] text = %q, want completed assistant", got)
	}
	if m.messages[2].Role != core.RoleTool {
		t.Fatalf("message[2] role = %s, want tool result", m.messages[2].Role)
	}
	if got := m.messages[3].TextContent; got != "second turn partial" {
		t.Fatalf("message[3] text = %q, want interrupted pending assistant", got)
	}

	llmMessages := m.buildMessagesForStream()
	if len(llmMessages) != 4 {
		t.Fatalf("next stream context message count = %d, want 4", len(llmMessages))
	}
	if llmMessages[2].Role != core.RoleTool {
		t.Fatalf("next stream context message[2] role = %s, want tool result", llmMessages[2].Role)
	}
}

func TestUpdate_StreamErrorPreservesUnpersistedSalvageWhenStoreUpdateFails(t *testing.T) {
	sess := &session.Session{ID: "stream-error-preserve-unpersisted", CreatedAt: time.Now()}
	userMsg := session.NewMessage(sess.ID, core.UserText("hello"), 0)
	userMsg.ID = 1
	completedAssistant := session.NewMessage(sess.ID, core.AssistantText("first turn"), 1)
	completedAssistant.ID = 2
	toolResult := session.NewMessage(sess.ID, core.ToolResultMessage("call-1", "read_file", "tool output", nil), 2)
	toolResult.ID = 3
	stalePending := session.NewMessage(sess.ID, core.AssistantText("stale second"), 3)
	stalePending.ID = 4

	baseStore := &mockStore{
		sessions: map[string]*session.Session{sess.ID: sess},
		messages: map[string][]session.Message{
			sess.ID: {*userMsg, *completedAssistant, *toolResult, *stalePending},
		},
	}
	store := &updateMessageFailStore{mockStore: baseStore, err: errors.New("database busy")}

	m := newTestChatModel(false)
	m.store = store
	m.sess = sess
	m.messages = []session.Message{*userMsg}
	m.pendingAssistantMsgID = stalePending.ID
	m.pendingAssistantSnapshot = core.AssistantText("second turn partial")
	m.pendingAssistantSnapshotSet = true
	m.completedAssistantTurns = 1
	m.streaming = true
	m.streamStartTime = time.Now().Add(-2 * time.Second)
	m.width = 80

	_, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(context.Canceled)})

	if len(m.messages) != 4 {
		t.Fatalf("in-memory message count after interrupt = %d, want 4; messages=%#v", len(m.messages), m.messages)
	}
	if got := m.messages[3].TextContent; got != "second turn partial" {
		t.Fatalf("interrupted assistant text = %q, want salvaged partial despite store update failure", got)
	}
	if got := m.messages[3].ID; got != stalePending.ID {
		t.Fatalf("interrupted assistant ID = %d, want stale pending row ID %d replaced in memory", got, stalePending.ID)
	}
	if got := store.messages[sess.ID][3].TextContent; got != "stale second" {
		t.Fatalf("store text = %q, want failed update to leave stale persisted row", got)
	}
}

func TestStartStreamRecoversFromStreamClosePanic(t *testing.T) {
	provider := panicCloseProvider{}
	m := newTestChatModel(false)
	m.provider = provider
	m.engine = engine.NewEngine(provider, nil)
	m.providerName = provider.Name()
	m.modelName = "panic-close-model"
	m.sess = &session.Session{ID: "stream-close-panic-test"}

	msg := m.startStream("hello")()
	if ev, ok := msg.(streamEventMsg); !ok || ev.event.Type != ui.StreamEventError {
		t.Fatalf("startStream returned %#v, want error stream event", msg)
	}

	m.WaitStreamDone()
}

type panicCloseProvider struct{}

func (p panicCloseProvider) Name() string { return "panic-close" }

func (p panicCloseProvider) Credential() string { return "test" }

func (p panicCloseProvider) Capabilities() core.Capabilities { return core.Capabilities{} }

func (p panicCloseProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	return panicCloseStream{}, nil
}

type panicCloseStream struct{}

func (s panicCloseStream) Recv() (core.Event, error) { return core.Event{}, io.EOF }

func (s panicCloseStream) Close() error { panic("close exploded") }

func TestStreamEventCoalescerMergesTextAndPreservesOrder(t *testing.T) {
	ch := make(chan ui.StreamEvent, 8)
	ch <- ui.TextEvent("a")
	ch <- ui.TextEvent("b")
	ch <- ui.TextEvent("c")
	ch <- ui.ToolStartEvent("id1", "shell", "", nil)
	ch <- ui.TextEvent("d")
	co := &streamEventCoalescer{ch: ch}

	ev, ok := co.next()
	if !ok || ev.Type != ui.StreamEventText || ev.Text != "abc" {
		t.Fatalf("expected merged text event %q, got ok=%v type=%v text=%q", "abc", ok, ev.Type, ev.Text)
	}

	ev, ok = co.next()
	if !ok || ev.Type != ui.StreamEventToolStart || ev.ToolCallID != "id1" {
		t.Fatalf("expected pending tool start event, got ok=%v type=%v", ok, ev.Type)
	}

	ev, ok = co.next()
	if !ok || ev.Type != ui.StreamEventText || ev.Text != "d" {
		t.Fatalf("expected trailing text event %q, got ok=%v type=%v text=%q", "d", ok, ev.Type, ev.Text)
	}

	close(ch)
	if _, ok = co.next(); ok {
		t.Fatal("expected closed channel to report ok=false")
	}
}

func TestCompletedToolPersistenceAdvancesDurableRunBoundary(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	sess := &session.Session{ID: "stream-boundary", Provider: "mock", ProviderKey: "mock", Model: "mock", Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, sess))
	user := session.NewMessage(sess.ID, core.UserText("question"), -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, user))

	m := newTestChatModel(false)
	m.store, m.sess = store, sess
	m.activeBranchAnchorID = user.ID
	m.runBoundary = runboundary.New("stream-run", []core.Message{core.UserText("question")}, user.ID, true, runboundary.ProviderContext{})
	_, responseCompleted, turnCompleted := m.streamPersistenceCallbacks(time.Now())
	assistant := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call-1", Name: "read_file"}}}}
	must.NoErr(t, responseCompleted(ctx, 0, assistant, core.TurnMetrics{}))
	tool := core.ToolResultMessage("call-1", "read_file", "result", nil)
	must.NoErr(t, turnCompleted(ctx, 0, []core.Message{tool}, core.TurnMetrics{}))

	boundary := m.runBoundary.CompletedSnapshot()
	if !boundary.Durable || boundary.DurableAnchorID <= user.ID {
		t.Fatalf("durable boundary = %#v, model anchor=%d", boundary, m.activeBranchAnchorID)
	}
	rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err)
	if len(rows) != 3 || rows[len(rows)-1].ID != boundary.DurableAnchorID || rows[len(rows)-1].Role != core.RoleTool {
		t.Fatalf("persisted rows = %#v", rows)
	}

	finalAssistant := core.AssistantText("final answer")
	must.NoErr(t, responseCompleted(ctx, 1, finalAssistant, core.TurnMetrics{}))
	must.NoErr(t, turnCompleted(ctx, 1, nil, core.TurnMetrics{}))
	finalBoundary := m.runBoundary.CompletedSnapshot()
	if !finalBoundary.Durable || finalBoundary.DurableAnchorID <= boundary.DurableAnchorID || len(finalBoundary.Messages) == 0 || finalBoundary.Messages[len(finalBoundary.Messages)-1].Role != core.RoleAssistant {
		t.Fatalf("final assistant boundary = %#v", finalBoundary)
	}
}

func TestStreamEventCoalescerDeliversMergedTextOnClose(t *testing.T) {
	ch := make(chan ui.StreamEvent, 4)
	ch <- ui.TextEvent("x")
	ch <- ui.TextEvent("y")
	close(ch)
	co := &streamEventCoalescer{ch: ch}

	ev, ok := co.next()
	if !ok || ev.Text != "xy" {
		t.Fatalf("expected merged %q before closure, got ok=%v text=%q", "xy", ok, ev.Text)
	}
	if _, ok = co.next(); ok {
		t.Fatal("expected closure on subsequent read")
	}
}

func TestGoalStreamElapsedOffset(t *testing.T) {
	m := newTestChatModel(false)
	now := time.Now()

	if got := m.goalStreamElapsedOffset(); got != 0 {
		t.Fatalf("no goal offset = %v, want 0", got)
	}

	paused := session.NewGoal("ship it", 0, now.Add(-10*time.Hour))
	paused.Status = session.GoalStatusPaused
	paused.TimeUsedSeconds = 18000
	m.sess = &session.Session{ID: "goal-timer-paused", Goal: paused}
	if got := m.goalStreamElapsedOffset(); got != 0 {
		t.Fatalf("paused goal offset = %v, want 0", got)
	}

	active := session.NewGoal("ship it", 0, now.Add(-10*time.Hour))
	active.TimeUsedSeconds = 18000
	m.sess = &session.Session{ID: "goal-timer", Goal: active}
	if got := m.goalStreamElapsedOffset(); got != 5*time.Hour {
		t.Fatalf("active goal offset = %v, want 5h", got)
	}
}

func TestRefreshStreamGoalElapsedUpdatesCurrentStream(t *testing.T) {
	m := newTestChatModel(false)
	now := time.Now()
	stale := session.NewGoal("ship it", 0, now.Add(-10*time.Hour))
	stale.TimeUsedSeconds = 18000
	fresh := stale.Clone()
	fresh.TimeUsedSeconds = 36000
	fresh.UpdatedAt = stale.UpdatedAt.Add(time.Second)
	const sessionID = "goal-timer-refresh"
	m.sess = &session.Session{ID: sessionID, Goal: stale}
	m.store = &mockStore{sessions: map[string]*session.Session{
		sessionID: {ID: sessionID, Goal: fresh},
	}}
	m.streaming = true
	m.streamStartTime = now
	m.streamElapsedOffset = m.goalStreamElapsedOffset()

	cmd := m.refreshStreamGoalElapsed(now)
	if cmd == nil {
		t.Fatal("active goal did not schedule refresh")
	}
	updated, _ := m.Update(cmd())
	m = updated.(*Model)
	if got := m.sess.Goal.TimeUsedSeconds; got != 36000 {
		t.Fatalf("refreshed goal time = %d, want 36000", got)
	}
	if got := m.streamElapsedOffset; got != 10*time.Hour {
		t.Fatalf("refreshed elapsed offset = %v, want 10h", got)
	}
}

func TestBeginUserResponseKeepsRunClockSeparateFromGoalElapsed(t *testing.T) {
	m := newTestChatModel(false)
	now := time.Now()
	goal := session.NewGoal("ship it", 0, now.Add(-10*time.Hour))
	goal.TimeUsedSeconds = 18000
	const sessionID = "goal-timer-begin"
	m.sess = &session.Session{ID: sessionID, Goal: goal}
	store := &mockStore{sessions: map[string]*session.Session{
		sessionID: {ID: sessionID, Goal: goal.Clone()},
	}}
	m.store = store

	updated, _ := m.beginUserResponse("continue", "> continue", nil)
	m = updated.(*Model)
	if !m.streaming {
		t.Fatal("expected streaming after beginUserResponse")
	}
	if elapsed := time.Since(m.streamStartTime); elapsed < 0 || elapsed > 2*time.Second {
		t.Fatalf("run elapsed = %v, want a fresh run clock", elapsed)
	}
	if elapsed := m.visibleStreamElapsed(); !withinGoalSeedTolerance(elapsed, 5*time.Hour) {
		t.Fatalf("visible elapsed = %v, want ~5h of goal pursuit", elapsed)
	}

	assistantSnapshot, _, _ := m.streamPersistenceCallbacks(m.streamStartTime)
	must.NoErr(t, assistantSnapshot(context.Background(), 0, core.AssistantText("working")))
	if len(store.added) != 1 {
		t.Fatalf("persisted messages = %d, want 1", len(store.added))
	}
	if got := time.Duration(store.added[0].DurationMs) * time.Millisecond; got < 0 || got > 2*time.Second {
		t.Fatalf("persisted duration = %v, want current-run duration", got)
	}
}

func withinGoalSeedTolerance(got, want time.Duration) bool {
	return got >= want-2*time.Second && got <= want+2*time.Second
}

func TestRunnerStreamPropagatesDiscoveryOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "without planner"
		if enabled {
			name = "with planner"
		}
		t.Run(name, func(t *testing.T) {
			m := newTestChatModel(false)
			if enabled {
				planner, err := tooldiscovery.NewPlanner(m.config.ToolDiscovery, mcp.NewManagerWithConfig(&mcp.Config{}), m.engine)
				must.NoErr(t, err)
				m.discoveryPlanner = planner
			}
			runner := &capturingChatRunner{requests: make(chan runpkg.Request, 1)}
			m.SetRunner(runner)
			done := make(chan any, 1)
			go func() { done <- m.startStream("check status")() }()
			select {
			case req := <-runner.requests:
				if req.EnableToolDiscovery != enabled {
					t.Errorf("EnableToolDiscovery = %v, want %v", req.EnableToolDiscovery, enabled)
				}
				if req.IncludeConfiguredTools == nil || *req.IncludeConfiguredTools {
					t.Error("chat must not reload configured tools")
				}
			case <-time.After(time.Second):
				t.Fatal("runner did not receive request")
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("stream command did not finish")
			}
		})
	}
}

func TestSysadminRecallTerminalFirstTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	agentsRegistry, err := agents.NewRegistry(agents.RegistryConfig{UseBuiltin: true})
	must.NoErr(t, err)
	a, err := agentsRegistry.Get("sysadmin")
	must.NoErr(t, err)
	for _, enabled := range []bool{false, true} {
		m := newTestChatModel(false)
		agent := *a
		agent.SessionHistory = enabled
		m.SetCurrentAgent(&agent)
		m.sess = &session.Session{ID: session.NewID(), Agent: "sysadmin", Origin: session.OriginTUI, Mode: session.ModeChat, CompactionSeq: -1}
		m.store = sessiontest.New(t)
		must.NoErr(t, m.store.Create(t.Context(), m.sess))
		p := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}).AddTextResponse("done")
		reg := engine.NewToolRegistry()
		must.NoErr(t, reg.Register(sessionrecall.New(core.SessionSearchToolName)))
		m.provider, m.engine = p, engine.NewEngine(p, reg)
		_ = m.startStream("hello")()
		select {
		case <-m.streamDone:
		case <-time.After(3 * time.Second):
			t.Fatal("stream did not finish")
		}
		calls := p.RecordedRequests()
		if len(calls) != 1 || slices.ContainsFunc(calls[0].Tools, func(spec core.ToolSpec) bool { return spec.Name == core.SessionSearchToolName }) != enabled {
			t.Fatalf("session_history=%v did not control first-turn search", enabled)
		}
	}
}

func (m *Model) buildMessagesForContextEstimate() []core.Message {
	m.contextEstimateMu.Lock()
	if m.streaming && len(m.streamingContextMessages) > 0 {
		messages := copyLLMMessages(m.streamingContextMessages)
		m.contextEstimateMu.Unlock()
		return messages
	}
	m.contextEstimateMu.Unlock()
	return m.buildMessages()
}

func TestCompletionLeavesReaderInHistory(t *testing.T) {
	m := newTestChatModel(true)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.messages = append(m.messages,
		*session.NewMessage(m.SessionID(), core.UserText("Start"), 0),
		*session.NewMessage(m.SessionID(), core.AssistantText(strings.Repeat("Earlier line.\n\n", 70)), 1),
		*session.NewMessage(m.SessionID(), core.UserText("Continue"), 2))
	m.streaming = true
	m.Update(streamEventMsg{event: ui.TextEvent("New answer")})
	m.View()
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m.View()
	if m.viewport.AtBottom() {
		t.Fatal("PageUp did not enter history")
	}
	offset := m.viewport.YOffset()
	m.Update(streamEventMsg{event: ui.DoneEvent(0)})
	m.View()
	if m.viewport.YOffset() != offset || m.viewport.AtBottom() {
		t.Fatalf("completion moved viewport from %d to %d", offset, m.viewport.YOffset())
	}
}

func TestFirstPageUpPreservesDistanceWhenLoadingCompactedHistory(t *testing.T) {
	ctx := t.Context()
	store := sessiontest.New(t)
	sess := &session.Session{ID: session.NewID(), Mode: session.ModeChat, Origin: session.OriginTUI, Provider: "mock", Model: "mock-model"}
	must.NoErr(t, store.Create(ctx, sess))
	add := func(msg core.Message) {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, -1)))
	}
	add(core.UserText("Inventory"))
	add(core.AssistantText(strings.Repeat("Archived item\n\n", 100)))
	_, _, _, err := session.ApplyCompaction(ctx, store, sess, nil, &engine.CompactionResult{NewMessages: []core.Message{
		core.UserText(engine.SummaryPrefix + "Brief"), core.AssistantText(engine.CompactionAckText),
	}})
	must.NoErr(t, err)
	add(core.UserText("What changed?"))
	add(core.AssistantText("Recent answer"))
	loaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	m := newStoredTestChatModel(store, loaded)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.View()
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m.View()
	if !m.olderScrollbackLoaded || m.viewport.AtBottom() || m.viewport.YOffset() == 0 {
		t.Fatal("first page should show nearby history")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if !strings.Contains(ui.StripANSI(m.View().Content), "Recent answer") || !m.viewport.AtBottom() {
		t.Fatal("one PageDown did not restore the latest answer")
	}
}
