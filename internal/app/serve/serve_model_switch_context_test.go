package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"strings"
	"testing"
	"time"
)

func TestInMemoryHandoverKeepsPriorSwitchAndSourceIdentity(t *testing.T) {
	f := newSwapFixture(t, 1, handoverSource)
	f.srv.store, f.previous.store, f.candidate.store = nil, nil, nil
	earlier := core.ModelSwapEventMessage(core.ModelSwapMarker{FromModel: "older-model", ToModel: "old-model", Status: core.ModelSwapSucceeded, BoundaryID: "prior"})
	seedRuntimeHistory(f.previous, []core.Message{core.UserText("original question"), earlier, core.AssistantText("original answer")}, false)
	f.target.finish = true
	f.srv.registerResponseID(f.previous, "prior-response", f.sessionID)
	code, response := doResponses(t, f.srv, `{"input":"switch and start","previous_response_id":"prior-response","provider":"new","model":"new-model","model_swap":{"mode":"auto","fallback":"handover"}}`)
	if code != 200 || response["model"] != "new-model" {
		t.Fatalf("handover response: %d %+v", code, response)
	}
	var markers []core.ModelSwapMarker
	for _, msg := range f.candidate.snapshotHistory() {
		if marker, ok := core.ParseModelSwapMarker(msg); ok {
			markers = append(markers, marker)
		}
	}
	if len(markers) != 2 || markers[0].BoundaryID != "prior" || markers[0].ToModel != "old-model" || markers[1].FromModel != "old-model" || markers[1].ToModel != "new-model" || markers[1].Status != core.ModelSwapSucceeded {
		t.Fatalf("runtime history switches=%+v after successful handover", markers)
	}
}

type handoverCommitGate struct {
	*session.SQLiteStore
	entered, resume chan struct{}
}

func (s handoverCommitGate) UpdateStreamingMessageWithTranscriptRev(ctx context.Context, id string, msg *session.Message, final bool) (int64, error) {
	if marker, ok := core.ParseModelSwapMarker(msg.ToLLMMessage()); ok && marker.Status == core.ModelSwapSucceeded {
		close(s.entered)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return s.SQLiteStore.UpdateStreamingMessageWithTranscriptRev(ctx, id, msg, final)
}

func TestHandoverCommittedDuringTimeoutKeepsArchivedHistoryOutOfFollowup(t *testing.T) {
	f := newSwapFixture(t, 1, handoverSource)
	f.target.finish = true
	gate := handoverCommitGate{f.store, make(chan struct{}), make(chan struct{})}
	f.srv.store = gate
	parent, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{}, startResponseRunOptions{uiSession: true, parentContext: parent})
	awaitSwitchSignal(t, gate.entered, "commit transaction")
	cancel(errResponseRunTimeout)
	close(gate.resume)
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if !session.HasCompactionBoundary(meta) || meta.Model != "new-model" {
		t.Fatalf("expected committed handover, model=%q boundary=%d", meta.Model, meta.CompactionSeq)
	}
	active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
	must.NoErr(t, err)
	if sessionMessagesContainText(active, "original question") {
		t.Fatal("old question isn't archived in SQLite")
	}
	cursor := f.run.snapshot()["continuation_response_id"]
	code, response := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"previous_response_id":%q,"input":"follow up","client_message_id":"follow-up"}`, cursor))
	if code != 200 || responseOutputText(t, response) != "resumed on target" {
		t.Fatalf("follow-up = %d %+v", code, response)
	}
	requests := f.target.RecordedRequests()
	if len(requests) != 1 || !requestContainsText(requests[0], "handover doc") || requestContainsText(requests[0], "original question") {
		t.Fatalf("next provider request should contain the briefing but no archived original context: requests=%+v", requests)
	}
}

type rejectFirstSwapRequest struct {
	core.Provider
	rejected bool
}

func (p *rejectFirstSwapRequest) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if !p.rejected {
		p.rejected = true
		return nil, errors.New("400 invalid message history")
	}
	return p.Provider.Stream(ctx, req)
}

type overflowOnFirstHandoverRequest struct {
	core.Provider
	calls int
}

func (p *overflowOnFirstHandoverRequest) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.calls++
	if p.calls == 2 {
		return nil, errors.New("context length exceeded")
	}
	return p.Provider.Stream(ctx, req)
}

func TestFailedModelSwitchKeepsPreviousContextAfterTargetCompaction(t *testing.T) {
	for _, tc := range []struct {
		name, strategy       string
		failCommit, overflow bool
	}{
		{name: "naive-stream", strategy: "naive"},
		{name: "handover-stream", strategy: "handover"},
		{name: "handover-commit", strategy: "handover", failCommit: true},
		{name: "handover-overflow", strategy: "handover", overflow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputLimit, briefingLength := 1000, 1200
			if tc.overflow {
				inputLimit, briefingLength = 10000, 100
			}
			llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "new", Model: "new-model", InputLimit: inputLimit}})
			t.Cleanup(func() { llm.RegisterConfigLimits(nil) })
			helper := func() core.Provider {
				return mockprovider.NewMockProvider("old").AddTextResponse(strings.Repeat("long generated handover ", briefingLength))
			}
			f := newSwapFixture(t, 0, helper)
			f.source.AddTextResponse("previous model reply")
			originalCompactor := &serveRuntimeCompactionErrorProvider{finalErr: errors.New("broken stream after compaction")}
			var p core.Provider = originalCompactor
			requestsAfterCompaction := func() []core.Request { return originalCompactor.calls }
			summary := "summary before stream failure"
			if tc.failCommit {
				compactor := &serveRuntimeCompactionProvider{}
				p = compactor
				requestsAfterCompaction = func() []core.Request { return compactor.calls }
				summary = "summary after runtime compaction"
				db := openSwitchTestDB(t, f.store)
				must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER reject_target_session BEFORE UPDATE OF provider_key ON sessions WHEN NEW.provider_key='new' BEGIN SELECT RAISE(ABORT,'injected model commit failure'); END`)))
			}
			if tc.strategy == "naive" {
				for _, msg := range []core.Message{core.UserText(strings.Repeat("long old context ", 1200)), core.AssistantText("historical answer")} {
					must.NoErr(t, f.store.AddMessage(t.Context(), f.sessionID, session.NewMessage(f.sessionID, msg, -1)))
				}
			} else {
				p = &rejectFirstSwapRequest{Provider: p}
			}
			if tc.overflow {
				p = &overflowOnFirstHandoverRequest{Provider: p}
			}
			f.candidate.provider, f.candidate.engine, f.candidate.autoCompact = p, engine.NewEngine(p, nil), true
			startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}}}, startResponseRunOptions{uiSession: true})
			f.waitSettled(t)
			targetRequests := requestsAfterCompaction()
			if len(targetRequests) < 2 || !requestContainsText(targetRequests[len(targetRequests)-1], summary) {
				t.Fatalf("target didn't resume after compaction: calls=%d status=%v", len(targetRequests), f.run.snapshot()["status"])
			}
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			_, markers := storedSwitches(t, f.store, f.sessionID)
			if f.run.snapshot()["status"] != "failed" || meta.Model != "old-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapFailed || markers[0].Strategy != tc.strategy {
				t.Fatalf("not the expected rollback: run=%v model=%q markers=%+v target calls=%d", f.run.snapshot()["status"], meta.Model, markers, len(originalCompactor.calls))
			}
			if session.HasCompactionBoundary(meta) {
				t.Errorf("failed switch published a compaction boundary at sequence %d", meta.CompactionSeq)
			}
			code, response := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"input":"follow-up","client_message_id":"follow-up","previous_response_id":%q}`, f.run.snapshot()["continuation_response_id"]))
			if code != 200 {
				t.Fatalf("follow-up = %d %+v", code, response)
			}
			requests := f.source.RecordedRequests()
			if len(requests) != 1 {
				t.Fatalf("previous model got %d requests", len(requests))
			}
			if !requestContainsText(requests[0], "original question") || !requestContainsText(requests[0], "original answer") || requestContainsText(requests[0], summary) {
				t.Errorf("previous context original question=%t original answer=%t target summary=%t", requestContainsText(requests[0], "original question"), requestContainsText(requests[0], "original answer"), requestContainsText(requests[0], summary))
			}
		})
	}
}

func TestFailedHandoverBriefingPersistsReportedUsage(t *testing.T) {
	f := newSwapFixture(t, 1, func() core.Provider {
		return mockprovider.NewMockProvider("old").AddTurn(mockprovider.MockTurn{Usage: core.Usage{InputTokens: 43, OutputTokens: 2}})
	})
	f.start(t)
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if status := f.run.snapshot()["status"]; status != "failed" {
		t.Fatalf("briefing without text did not fail: %v", status)
	}
	if meta.InputTokens != 43 || meta.OutputTokens != 2 {
		t.Errorf("failed briefing consumed a reported 43/2 tokens, persisted %d/%d", meta.InputTokens, meta.OutputTokens)
	}
}

func TestStoppedHandoverIncludesBriefingUsageInNextResponse(t *testing.T) {
	f := newSwapFixture(t, 1, func() core.Provider {
		return mockprovider.NewMockProvider("old").AddTurn(mockprovider.MockTurn{Text: "handover doc", Usage: core.Usage{InputTokens: 43, OutputTokens: 2}})
	})
	f.start(t)
	waitForResponseRunEvent(t, f.run, "response.output_text.delta")
	f.stop(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if meta.Model != "new-model" || meta.InputTokens != 43 {
		t.Fatalf("stopped run did not commit/finalize usage: model=%q input=%d", meta.Model, meta.InputTokens)
	}
	current, ok := f.manager.Get(f.sessionID)
	if !ok || current != f.candidate {
		t.Fatal("retained runtime isn't target")
	}
	code, response := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"input":"next","client_message_id":"next","previous_response_id":%q}`, f.run.snapshot()["continuation_response_id"]))
	if code != 200 {
		t.Fatalf("follow-up = %d %+v", code, response)
	}
	if usage, ok := response["session_usage"].(map[string]any); !ok || usage["input_tokens"] != float64(43) {
		t.Errorf("stored handover input usage=%d, next response session_usage=%v", meta.InputTokens, response["session_usage"])
	}
}

type blockedSwitchInputStore struct {
	*session.SQLiteStore
	entered chan struct{}
}

func (s blockedSwitchInputStore) AppendMessagesWithTranscriptRev(ctx context.Context, id string, rows []*session.Message) (int64, error) {
	for _, row := range rows {
		if row.TextContent == "switch and start" {
			close(s.entered)
			<-ctx.Done()
			return 0, ctx.Err()
		}
	}
	return s.SQLiteStore.AppendMessagesWithTranscriptRev(ctx, id, rows)
}

func TestStopBeforeSwitchInputHasNoMarker(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	entered := make(chan struct{})
	f.candidate.store = blockedSwitchInputStore{f.store, entered}
	f.start(t)
	awaitSwitchSignal(t, entered, "opening input write")
	f.stop(t)
	rows, markers := storedSwitches(t, f.store, f.sessionID)
	if status := f.run.snapshot()["status"]; status != "cancelled" || f.target.calls.Load() != 0 || len(rows) != 2 || len(markers) != 0 {
		t.Fatalf("Stop before trigger persisted: status=%v target calls=%d rows=%+v markers=%+v", status, f.target.calls.Load(), rows, markers)
	}
}

func TestProviderCancellationWithoutUserStopFailsModelSwitch(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	p := mockprovider.NewMockProvider("new").AddError(errors.Join(errors.New("provider internal request aborted"), context.Canceled))
	f.candidate.provider, f.candidate.engine = p, engine.NewEngine(p, nil)
	f.start(t)
	f.waitSettled(t)
	_, markers := storedSwitches(t, f.store, f.sessionID)
	if f.run.snapshot()["status"] != "failed" || len(markers) != 1 || markers[0].Status != core.ModelSwapFailed {
		t.Fatalf("provider cancelled itself without user Stop: run=%v markers=%+v", f.run.snapshot()["status"], markers)
	}
}

func TestStoppedHandoverCannotCommitWithUnstoredOutput(t *testing.T) {
	f := newSwapFixture(t, 1, handoverSource)
	db := openSwitchTestDB(t, f.store)
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER refuse_retry_output BEFORE INSERT ON messages WHEN NEW.role='assistant' AND NEW.text_content='partial target answer' BEGIN SELECT RAISE(ABORT,'assistant text failed to persist'); END`)))
	f.start(t)
	waitForResponseRunEvent(t, f.run, "response.output_text.delta")
	f.stop(t)
	rows, markers := storedSwitches(t, f.store, f.sessionID)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if visibleSwitchTextCount(rows, "partial target answer") != 0 {
		t.Fatal("fixture unexpectedly persisted target answer")
	}
	if meta.Model != "old-model" || session.HasCompactionBoundary(meta) || len(markers) != 1 || markers[0].Status == core.ModelSwapSucceeded {
		t.Fatalf("stopped retry whose output could not persist: run=%v model=%v boundary=%v markers=%+v", f.run.snapshot()["status"], meta.Model, meta.CompactionSeq, markers)
	}
}

func TestStopDuringHandoverBriefingCancelsDespiteHelperError(t *testing.T) {
	f := newSwapFixture(t, 1, handoverSource)
	factory := f.srv.runtimeFactory
	entered := make(chan struct{})
	f.srv.runtimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		if req.SessionID == "" && req.Provider == "old" {
			close(entered)
			<-ctx.Done()
			return nil, errors.New("briefing helper pipe closed")
		}
		return factory(ctx, req)
	}
	f.start(t)
	awaitSwitchSignal(t, entered, "briefing helper setup")
	f.stop(t)
	_, markers := storedSwitches(t, f.store, f.sessionID)
	if f.run.snapshot()["status"] != "cancelled" || len(markers) != 1 || markers[0].Status != core.ModelSwapCancelled {
		t.Fatalf("user stopped briefing before retry, but run=%v markers=%+v", f.run.snapshot()["status"], markers)
	}
}

type effortSwitchAppendGate struct {
	*session.SQLiteStore
	entered, release chan struct{}
}

func (g *effortSwitchAppendGate) AddMessageWithTranscriptRev(ctx context.Context, id string, row *session.Message) (int64, error) {
	if _, ok := core.ParseModelSwapMarker(row.ToLLMMessage()); ok {
		close(g.entered)
		select {
		case <-g.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return g.SQLiteStore.AddMessageWithTranscriptRev(ctx, id, row)
}

func TestDelayedEffortSwitchPreservesConcurrentGeneratedTitle(t *testing.T) {
	f := newSwapFixture(t, 0, func() core.Provider { return mockprovider.NewMockProvider("old") })
	gate := &effortSwitchAppendGate{SQLiteStore: f.store, entered: make(chan struct{}), release: make(chan struct{})}
	f.previous.store = session.NewLoggingStore(gate, nil)
	p := newServeRunPersistence(f.previous, f.sessionID, 1, serveRunSpec{persisted: true}, nil, nil, false, "")
	p.initialPersisted = true
	done := make(chan error, 1)
	go func() {
		done <- p.persistRuntimeSwitch(t.Context(), engine.RuntimeSwitch{PreviousModel: "old-model", Model: "old-model", ReasoningEffort: "high", BoundaryID: "fake-run:model-switch:1"})
	}()
	awaitSwitchSignal(t, gate.entered, "slow marker append")
	// A concurrent auto-title job updates only title fields.
	genErr := f.store.UpdateGeneratedTitle(t.Context(), f.sessionID, "Concurrent title", "Concurrent title long", time.Now(), 0)
	meta, readErr := f.store.Get(t.Context(), f.sessionID)
	close(gate.release)
	must.NoErr(t, awaitSwitchSignal(t, done, "marker commit"))
	must.NoErr(t, genErr)
	must.NoErr(t, readErr)
	if meta.GeneratedShortTitle != "Concurrent title" {
		t.Fatalf("title setup did not commit: %+v", meta)
	}
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if meta.ReasoningEffort != "high" || meta.GeneratedShortTitle != "Concurrent title" {
		t.Fatalf("after a successful effort switch: effort=%q title=%q; want high and Concurrent title", meta.ReasoningEffort, meta.GeneratedShortTitle)
	}
}

type jobNoticeSwitchStore struct {
	*session.SQLiteStore
	status       string
	beforeMarker func() error
}

func (s jobNoticeSwitchStore) AddMessageWithTranscriptRev(ctx context.Context, id string, msg *session.Message) (int64, error) {
	if marker, ok := core.ParseModelSwapMarker(msg.ToLLMMessage()); ok && marker.Status == s.status {
		if err := s.beforeMarker(); err != nil {
			return 0, err
		}
	}
	return s.SQLiteStore.AddMessageWithTranscriptRev(ctx, id, msg)
}

func TestIdleVoiceEffortSwitchPreservesConcurrentJobNotice(t *testing.T) {
	h := liveModelHarness(t)
	const id = "model-test"
	must.NoErr(t, h.store.AddMessage(t.Context(), id, session.NewMessage(id, core.AssistantText("baseline answer"), -1)))
	pc := h.server.cfgRef.Providers["openai"]
	pc.ModelConfigs = []config.ProviderModelConfig{{ID: "astra", ReasoningEfforts: []string{"low", "high"}}}
	h.server.cfgRef.Providers["openai"] = pc
	if got := controlModelEffort(t, h, "astra", "high"); got.Status != "switched" {
		t.Fatalf("initial switch: %+v", got)
	}
	path, err := session.SessionInputStoreIdentity(h.store)
	must.NoErr(t, err)
	jobsHost := &serveServer{store: sessiontest.Open(t, path)}
	const notice = "job finished while voice switch saved"
	h.server.store = jobNoticeSwitchStore{h.store, core.ModelSwapSucceeded, func() error {
		return jobsHost.notifyQueuedAgentWebNotice(t.Context(), "finished-job", id, notice, core.JobNotificationProvenance{JobID: "job"})
	}}
	if got := controlModelEffort(t, h, "current", "low"); got.Status != "switched" {
		t.Fatalf("effort switch: %+v", got)
	}
	h.server.store = h.store
	rt, _ := h.server.sessionMgr.Get(id)
	if rows, _ := storedSwitches(t, h.store, id); visibleSwitchTextCount(rows, notice) != 1 {
		t.Fatal("job notice did not persist at switch")
	}
	d := serveLiveDelegator{server: h.server, live: h.record}
	must.NoErr(t, d.Run(t.Context(), live.DelegationRequest{Input: "Did my job finish?"}, func(live.DelegationChunk) {}))
	rows, _ := storedSwitches(t, h.store, id)
	requests := rt.provider.(*mockprovider.MockProvider).RecordedRequests()
	if len(requests) != 1 || !requestContainsText(requests[0], notice) || visibleSwitchTextCount(rows, notice) != 1 {
		t.Fatalf("job notice after delegation: in provider context=%v, durable count=%d (requests=%d)", len(requests) > 0 && requestContainsText(requests[0], notice), visibleSwitchTextCount(rows, notice), len(requests))
	}
}

func TestConcurrentJobNoticeKeepsHandoverTriggerInActiveContext(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "completed"
		if stop {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			f := newSwapFixture(t, 1, handoverSource)
			f.target.finish = !stop
			path, err := session.SessionInputStoreIdentity(f.store)
			must.NoErr(t, err)
			jobsHost := &serveServer{store: sessiontest.Open(t, path)}
			const notice = "job finished concurrently"
			f.candidate.store = jobNoticeSwitchStore{f.store, core.ModelSwapStarted, func() error {
				return jobsHost.notifyQueuedAgentWebNotice(t.Context(), "finished-job", f.sessionID, notice, core.JobNotificationProvenance{JobID: "job"})
			}}
			f.start(t)
			if stop {
				waitForResponseRunEvent(t, f.run, "response.output_text.delta")
				f.stop(t)
			} else {
				f.waitSettled(t)
			}
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
			must.NoErr(t, err)
			rows, _ := storedSwitches(t, f.store, f.sessionID)
			if status := f.run.snapshot()["status"]; status != name || meta.Model != "new-model" || visibleSwitchTextCount(rows, notice) != 1 || visibleSwitchTextCount(active, "switch and start") != 1 {
				t.Fatalf("%s handover lost concurrent notice or archived its own trigger: status=%v model=%q active=%+v", name, status, meta.Model, active)
			}
		})
	}
}

type rejectNaiveCompactedHistory struct {
	serveRuntimeCompactionProvider
	rejectAfterCompaction bool
	requests              []core.Request
}

func (p *rejectNaiveCompactedHistory) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.requests = append(p.requests, req)
	if p.rejectAfterCompaction && requestContainsText(req, "summary after runtime compaction") && !requestContainsText(req, "handover doc") {
		return nil, errors.New("400 invalid_request: messages contain incompatible reasoning")
	}
	return p.serveRuntimeCompactionProvider.Stream(ctx, req)
}

func TestHandoverAfterNaiveCompactionActivatesBriefingNotRejectedSummary(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "new", Model: "new-model", InputLimit: 1000}})
	t.Cleanup(func() { llm.RegisterConfigLimits(nil) })
	f := newSwapFixture(t, 0, handoverSource)
	for _, msg := range []core.Message{core.UserText(strings.Repeat("long old context ", 1200)), core.AssistantText("historical answer")} {
		must.NoErr(t, f.store.AddMessage(t.Context(), f.sessionID, session.NewMessage(f.sessionID, msg, -1)))
	}
	p := &rejectNaiveCompactedHistory{rejectAfterCompaction: true}
	f.candidate.provider, f.candidate.engine, f.candidate.autoCompact = p, engine.NewEngine(p, nil), true
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}}}, startResponseRunOptions{uiSession: true})
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	_, markers := storedSwitches(t, f.store, f.sessionID)
	if meta.Model != "new-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || markers[0].Strategy != "handover" || !requestContainsText(p.requests[len(p.requests)-1], "handover doc") {
		t.Fatalf("fixture didn't perform successful handover: model %s markers %+v status %v (%d requests)", meta.Model, markers, f.run.snapshot()["status"], len(p.requests))
	}
	active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
	must.NoErr(t, err)
	code, _ := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"input":"follow up","client_message_id":"replay","previous_response_id":%q}`, f.run.snapshot()["continuation_response_id"]))
	if !sessionMessagesContainText(active, "handover doc") || sessionMessagesContainText(active, "summary after runtime compaction") || code != 200 {
		t.Fatalf("successful handover persisted rejected attempt context instead of briefing: boundary=%d (briefing active=%t, stale summary active=%t), follow-up HTTP %d", meta.CompactionSeq, sessionMessagesContainText(active, "handover doc"), sessionMessagesContainText(active, "summary after runtime compaction"), code)
	}
}

func TestOrphanedHandoverBriefingRetainsDurableStrategy(t *testing.T) {
	summarizing := make(chan struct{})
	f := newSwapFixture(t, 1, func() core.Provider {
		return &cancelledSwapProvider{MockProvider: mockprovider.NewMockProvider("old"), started: summarizing}
	})
	f.start(t)
	awaitSwitchSignal(t, summarizing, "handover summary call")
	live := recoveredSwitches(f.run)
	// Simulate the process dying while the briefing helper is still blocked.
	expireSwitchLease(t, f)
	orphans, err := f.store.RecoverExpiredResponseRuns(t.Context(), 10)
	must.NoErr(t, err)
	_, saved := storedSwitches(t, f.store, f.sessionID)
	f.run.cancelRun()
	f.waitSettled(t)
	if len(orphans) != 1 || len(live) != 1 || len(saved) != 1 || live[0].Strategy != "handover" || saved[0].Status != core.ModelSwapInterrupted {
		t.Fatalf("unexpected fixtures, orphans=%+v live=%+v saved=%+v", orphans, live, saved)
	}
	if live[0].BoundaryID != saved[0].BoundaryID || saved[0].Strategy != live[0].Strategy {
		t.Fatalf("recovery knows pending handover (%+v), but the durable row loses strategy if this process dies (%+v)", live[0], saved[0])
	}
}

func expireSwitchLease(t *testing.T, f *stoppedSwapFixture) {
	t.Helper()
	db := openSwitchTestDB(t, f.store)
	must.NoErr(t, must.ErrOf(db.ExecContext(t.Context(), `UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id=?`, f.run.id)))
}

type afterHandoverToolRound struct {
	core.Provider
	entered chan struct{}
	calls   int
}

func (p *afterHandoverToolRound) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.calls++
	if p.calls == 2 {
		close(p.entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p.Provider.Stream(ctx, req)
}

func retryToolResults(rows []session.Message) int {
	var count int
	for _, row := range rows {
		for _, part := range row.Parts {
			if result := part.ToolResult; result != nil && result.ID == "retry_tool" && result.Content == "tool ok" {
				count++
			}
		}
	}
	return count
}

func TestOrphanedHandoverKeepsCommittedContextAndRecordedToolRound(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	tool := &serveRuntimeTestTool{}
	tools := engine.NewToolRegistry()
	tools.Register(tool)
	mock := mockprovider.NewMockProvider("new").AddTurn(mockprovider.MockTurn{
		Text: "partial retry answer", ToolCalls: []core.ToolCall{pendingTestCall("retry_tool", tool.Spec().Name)},
	})
	gate := &afterHandoverToolRound{Provider: mock, entered: make(chan struct{})}
	p := rejectOriginalSwitchHistory{gate}
	f.candidate.provider, f.candidate.engine = p, engine.NewEngine(p, tools)
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3}, startResponseRunOptions{uiSession: true})
	awaitSwitchSignal(t, gate.entered, "target call after durable tool round")
	before, pending := storedSwitches(t, f.store, f.sessionID)
	if len(pending) != 1 || pending[0].Status != core.ModelSwapSucceeded || visibleSwitchTextCount(before, "partial retry answer") != 1 || retryToolResults(before) != 1 {
		t.Fatalf("handover did not store the retry tool round before the lease loss: markers=%+v rows=%+v", pending, before)
	}
	expireSwitchLease(t, f)
	orphans, err := f.store.RecoverExpiredResponseRuns(t.Context(), 10)
	must.NoErr(t, err)
	again, err := f.store.RecoverExpiredResponseRuns(t.Context(), 10)
	must.NoErr(t, err)
	f.run.cancelRun()
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
	must.NoErr(t, err)
	after, markers := storedSwitches(t, f.store, f.sessionID)
	if len(orphans) != 1 || len(again) != 0 || meta.Model != "new-model" || !session.HasCompactionBoundary(meta) || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || markers[0].Strategy != "handover" || markers[0].BoundaryID != pending[0].BoundaryID {
		t.Fatalf("orphan recovery changed active model/context or lost the marker: model=%q boundary=%d markers=%+v recovered=%d/%d", meta.Model, meta.CompactionSeq, markers, len(orphans), len(again))
	}
	if sessionMessagesContainText(active, "original question") || !sessionMessagesContainText(active, "handover doc") || retryToolResults(active) != 1 {
		t.Fatalf("recovered session lost the target's context: %+v", active)
	}
	if len(before) != len(after) || visibleSwitchTextCount(after, "partial retry answer") != 1 || retryToolResults(after) != 1 {
		t.Fatalf("orphan recovery lost or duplicated the retry output: %d → %d rows, tool results=%d", len(before), len(after), retryToolResults(after))
	}
	for i, row := range after {
		if row.ID != before[i].ID || (row.Role != core.RoleEvent && row.TextContent != before[i].TextContent) {
			t.Fatalf("orphan recovery rewrote row %d: before=%+v after=%+v", i, before[i], row)
		}
	}
}

type compactThenDiscardProvider struct {
	serveRuntimeCompactionProvider
	compactedCalls int
}

func (p *compactThenDiscardProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if !requestContainsText(req, "summary after runtime compaction") {
		return p.serveRuntimeCompactionProvider.Stream(ctx, req)
	}
	p.compactedCalls++
	if p.compactedCalls != 1 {
		return &serveRuntimeTestStream{events: []core.Event{{Type: core.EventTextDelta, Text: "final answer after retry"}}}, nil
	}
	return &serveRuntimeTestStream{events: []core.Event{
		{Type: core.EventTextDelta, Text: "discarded partial answer"},
		{Type: core.EventError, Err: &corestream.StreamIncompleteError{}},
	}}, nil
}

func TestNaiveSwitchCompactionSurvivesAnswerDiscard(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "new", Model: "new-model", InputLimit: 1000}})
	t.Cleanup(func() { llm.RegisterConfigLimits(nil) })
	f := newSwapFixture(t, 0, handoverSource)
	for _, msg := range []core.Message{core.UserText(strings.Repeat("long old context ", 1200)), core.AssistantText("historical answer")} {
		must.NoErr(t, f.store.AddMessage(t.Context(), f.sessionID, session.NewMessage(f.sessionID, msg, -1)))
	}
	p := &compactThenDiscardProvider{}
	f.candidate.provider, f.candidate.engine, f.candidate.autoCompact = p, engine.NewEngine(p, nil), true
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}}}, startResponseRunOptions{uiSession: true})
	f.waitSettled(t)
	waitForResponseRunEvent(t, f.run, "response.attempt.discard")
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
	must.NoErr(t, err)
	rows, markers := storedSwitches(t, f.store, f.sessionID)
	if meta.Model != "new-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || markers[0].Strategy != "naive" || !session.HasCompactionBoundary(meta) {
		t.Fatalf("naive switch didn't commit its compaction: model=%q markers=%+v boundary=%d", meta.Model, markers, meta.CompactionSeq)
	}
	if len(active) == 0 || !strings.Contains(active[0].TextContent, "summary after runtime compaction") || visibleSwitchTextCount(active, "final answer after retry") != 1 || visibleSwitchTextCount(rows, "final answer after retry") != 1 || sessionMessagesContainText(rows, "discarded partial answer") {
		t.Fatalf("discarded output altered active context or duplicated the answer: active=%+v", active)
	}
}

type observedHandoverTool struct {
	serveRuntimeTestTool
	executed chan struct{}
}

func (t observedHandoverTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	close(t.executed)
	return t.serveRuntimeTestTool.Execute(ctx, args)
}

func TestUnstoredToolResultKeepsCommittedHandover(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	db := openSwitchTestDB(t, f.store)
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER refuse_handover_tool_result BEFORE INSERT ON messages WHEN NEW.role='tool' BEGIN SELECT RAISE(ABORT,'injected handover tool result write failure'); END`)))
	tool := &observedHandoverTool{executed: make(chan struct{})}
	tools := engine.NewToolRegistry()
	tools.Register(tool)
	mock := mockprovider.NewMockProvider("new").AddTurn(mockprovider.MockTurn{
		Text: "partial retry answer", ToolCalls: []core.ToolCall{pendingTestCall("retry_tool", tool.Spec().Name)},
	}).AddTextResponse("answer after tool result")
	p := rejectOriginalSwitchHistory{mock}
	f.candidate.provider, f.candidate.engine = p, engine.NewEngine(p, tools)
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3}, startResponseRunOptions{uiSession: true})
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	rows, markers := storedSwitches(t, f.store, f.sessionID)
	awaitSwitchSignal(t, tool.executed, "handover retry tool execution")
	if status := f.run.snapshot()["status"]; status != "failed" || meta.Model != "new-model" || !session.HasCompactionBoundary(meta) || len(markers) != 1 || markers[0].Strategy != "handover" || markers[0].Status != core.ModelSwapSucceeded || retryToolResults(rows) != 0 {
		t.Fatalf("handover with failed retry output write: status=%v model=%q boundary=%d markers=%+v rows=%+v", status, meta.Model, meta.CompactionSeq, markers, rows)
	}
}

type baseSwitchTestStore struct{ session.Store }

func TestLoggingStoreWithOnlyBaseMethodsCommitsHandover(t *testing.T) {
	f := newSwapFixture(t, 1, handoverSource)
	plain := session.NewLoggingStore(baseSwitchTestStore{f.store}, nil)
	f.srv.store, f.previous.store, f.candidate.store = plain, plain, plain
	f.target.finish = true
	f.srv.registerResponseID(f.previous, "prior-response", f.sessionID)
	code, response := doResponses(t, f.srv, `{"input":"switch and start","previous_response_id":"prior-response","provider":"new","model":"new-model","model_swap":{"mode":"auto","fallback":"handover"}}`)
	if code != 200 {
		t.Fatalf("handover response: %d %+v", code, response)
	}
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	_, markers := storedSwitches(t, f.store, f.sessionID)
	if !session.HasCompactionBoundary(meta) || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded {
		t.Fatalf("handover for base Store methods left boundary=%d markers=%+v", meta.CompactionSeq, markers)
	}
}
