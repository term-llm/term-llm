package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestChatHistoryReplacementModelSwitchIsAtomic(t *testing.T) {
	for _, tc := range []struct {
		name        string
		targetError error
		status      int
	}{
		{"success", nil, http.StatusOK},
		{"failure", errors.New("target rejected request"), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t, 0, handoverSource)
			// Begin with an applied marker so the failure case checks that replacement
			// doesn't remove existing markers or insert a marker for an uncommitted turn.
			prior := core.ModelSwapEventMessage(core.ModelSwapMarker{FromModel: "earlier", ToModel: "old-model", BoundaryID: "prior", Status: core.ModelSwapSucceeded})
			must.NoErr(t, f.store.AddMessage(t.Context(), f.sessionID, session.NewMessage(f.sessionID, prior, -1)))
			beforeRows, beforeMarkers := storedSwitches(t, f.store, f.sessionID)
			if tc.targetError == nil {
				f.source.AddTextResponse("new answer")
			} else {
				f.source.AddError(tc.targetError)
			}
			req := webtest.JSON(http.MethodPost, "/v1/chat/completions", `{"model":"second","messages":[{"role":"user","content":"original question (edited)"},{"role":"assistant","content":"original answer"},{"role":"user","content":"new question"}]}`)
			req.Header.Set(requestSessionIDHeader, f.sessionID)
			webtest.Status(t, webtest.Serve(f.srv.handleChatCompletions, req), tc.status)
			requests := f.source.RecordedRequests()
			if len(requests) != 1 || requests[0].Model != "second" || !requestContainsText(requests[0], "original question (edited)") {
				t.Fatalf("replacement provider requests = %+v", requests)
			}
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			rows, markers := storedSwitches(t, f.store, f.sessionID)
			if tc.targetError != nil {
				if meta.Model != "old-model" || !reflect.DeepEqual(rows, beforeRows) || !slices.Equal(markers, beforeMarkers) {
					t.Fatalf("rejected replacement changed stored model/history: model=%q rows=%+v markers=%+v", meta.Model, rows, markers)
				}
				return
			}
			if meta.Model != "second" || len(markers) != 2 || markers[0] != beforeMarkers[0] || markers[1].FromModel != "old-model" || markers[1].ToModel != "second" || markers[1].Status != core.ModelSwapSucceeded || !sessionMessagesContainText(rows, "new answer") {
				t.Fatalf("successful replacement didn't record old-model → second: model=%q markers=%+v rows=%+v", meta.Model, markers, rows)
			}
		})
	}
}

func TestMessagesReplayUsesCommittedChatModelAndKeepsSwitch(t *testing.T) {
	for _, tc := range []struct{ name, history string }{
		{"full", `{"role":"user","content":"original question"},{"role":"assistant","content":"original answer"},{"role":"user","content":"next"},{"role":"assistant","content":"chat answer"}`},
		{"compacted", `{"role":"user","content":"Summary of the prior discussion"},{"role":"assistant","content":"Understood"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t, 0, handoverSource)
			f.source.AddTextResponse("chat answer").AddTextResponse("messages answer")
			send := func(handler http.HandlerFunc, path, body string) {
				t.Helper()
				req := webtest.JSON(http.MethodPost, path, body)
				req.Header.Set(requestSessionIDHeader, f.sessionID)
				webtest.Status(t, webtest.Serve(handler, req), http.StatusOK)
			}
			send(f.srv.handleChatCompletions, "/v1/chat/completions", `{"model":"second","messages":[{"role":"user","content":"next"}]}`)
			_, before := storedSwitches(t, f.store, f.sessionID)
			if len(before) != 1 || before[0].Status != core.ModelSwapSucceeded {
				t.Fatalf("chat didn't commit the switch: %+v", before)
			}
			send(f.srv.handleAnthropicMessages, "/v1/messages", fmt.Sprintf(`{"model":"client-alias","max_tokens":1024,"messages":[%s,{"role":"user","content":"last"}]}`, tc.history))
			requests := f.source.RecordedRequests()
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			_, after := storedSwitches(t, f.store, f.sessionID)
			if len(requests) != 2 || requests[1].Model != "second" || meta.Model != "second" || !slices.Equal(before, after) {
				t.Fatalf("messages replay rewrote committed chat settings: requests=%+v model=%q switches=%+v", requests, meta.Model, after)
			}
		})
	}
}

func TestModelSwitchSettlementPreservesEffectiveNestedEffort(t *testing.T) {
	for _, tc := range []struct {
		name, effort   string
		handover, fail bool
	}{
		{name: "applied-high", effort: "high"},
		{name: "applied-default"},
		{name: "failed-naive", effort: "high", fail: true},
		{name: "failed-handover", effort: "high", handover: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t, 0, handoverSource)
			tool := &serveRuntimeTestTool{}
			tools := engine.NewToolRegistry()
			tools.Register(tool)
			mock := mockprovider.NewMockProvider("new").AddToolCall("tool-1", tool.Spec().Name, nil)
			if tc.fail {
				mock.AddError(errors.New("403 forbidden"))
			} else {
				mock.AddTextResponse("answer")
			}
			gate := newGatedFirstTurnProvider(mock)
			var provider core.Provider = gate
			if tc.handover {
				provider = rejectOriginalSwitchHistory{gate}
			}
			f.candidate.provider, f.candidate.engine = provider, engine.NewEngine(provider, tools)
			startSwitchTurn(t, f, []core.Message{core.UserText("switch model and use tool")}, core.Request{ReasoningEffort: "medium", Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3}, startResponseRunOptions{uiSession: true})
			awaitSwitchSignal(t, gate.entered, "first target call")
			var outcomes int // a second one would undo a model picked since the first
			f.run.mu.Lock()
			next := f.run.coarseEvent
			f.run.coarseEvent = func(event string, payload map[string]any) {
				if next != nil {
					next(event, payload)
				}
				if event == "response.model_switch" && payload["swap_status"] == core.ModelSwapSucceeded && payload["boundary_id"] == f.run.id+":model-swap" {
					outcomes++
				}
			}
			f.run.mu.Unlock()
			req := webtest.JSON(http.MethodPost, "/v1/sessions/"+f.sessionID+"/runtime/effort", fmt.Sprintf(`{"model":"new-model","reasoning_effort":%q}`, tc.effort))
			result := webtest.Serve(func(w http.ResponseWriter, r *http.Request) { f.srv.handleSessionRuntimeEffort(w, r, f.sessionID) }, req)
			close(gate.release)
			webtest.Status(t, result, http.StatusOK)
			f.waitSettled(t)
			reqs := mock.RecordedRequests()
			if len(reqs) != 2 || reqs[0].ReasoningEffort != "medium" || reqs[1].ReasoningEffort != tc.effort {
				t.Fatalf("target requests didn't apply nested effort %q: %+v", tc.effort, reqs)
			}
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			_, markers := storedSwitches(t, f.store, f.sessionID)
			snap := f.run.snapshot()
			if len(markers) != 2 || markers[1].ToEffort != tc.effort {
				t.Fatalf("opening and nested markers = %+v", markers)
			}
			if tc.fail { // after the tool round, which committed the switch
				wantStrategy := "naive"
				if tc.handover {
					wantStrategy = "handover"
				}
				if snap["status"] != "failed" || meta.Model != "new-model" || meta.ReasoningEffort != tc.effort || markers[0].Strategy != wantStrategy || markers[0].Status != core.ModelSwapSucceeded || markers[1].Status != core.ModelSwapSucceeded {
					t.Fatalf("failure after committed %s switch lost it or the nested effort: model=%q effort=%q markers=%+v recovery=%+v", wantStrategy, meta.Model, meta.ReasoningEffort, markers, snap)
				}
			} else if snap["status"] != "completed" || meta.ReasoningEffort != tc.effort || snap["reasoning_effort"] != tc.effort || outcomes != 1 {
				t.Fatalf("switch settlement rewound nested effort %q: stored=%q recovery=%v outcomes=%d", tc.effort, meta.ReasoningEffort, snap["reasoning_effort"], outcomes)
			}
		})
	}
}

type rejectOriginalSwitchHistory struct{ core.Provider }

func (p rejectOriginalSwitchHistory) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if requestContainsText(req, "original question") {
		return nil, errors.New("400 invalid_request: messages contain incompatible reasoning")
	}
	return p.Provider.Stream(ctx, req)
}

func TestFailedModelSwitchPreservesReasoningModeOnContinuation(t *testing.T) {
	f := newSwapFixture(t, 0, func() core.Provider { return mockprovider.NewMockProvider("old") })
	sess, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	// Both models support standard/pro, so the leaked mode affects the next turn.
	sess.Provider, sess.ProviderKey, sess.Model, sess.ReasoningMode = "openai", "openai", "gpt-5.6-sol", "standard"
	must.NoErr(t, f.store.Update(t.Context(), sess))
	f.previous.providerKey, f.previous.defaultModel = "openai", "gpt-5.6-sol"
	f.source.AddTextResponse("old model reply")
	f.candidate.providerKey, f.candidate.defaultModel = "openai", "gpt-5.6-terra"
	target := mockprovider.NewMockProvider("openai").AddError(errors.New("target rejected request"))
	f.candidate.provider, f.candidate.engine = target, engine.NewEngine(target, nil)
	factory := f.srv.runtimeFactory
	f.srv.runtimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		if req.Model == "gpt-5.6-terra" {
			return f.candidate, nil
		}
		return factory(ctx, req)
	}
	cursor := f.srv.latestDurableResponseIDForSession(t.Context(), f.sessionID)
	code, body := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"previous_response_id":%q,"input":"failed swap","client_message_id":"mode-swap","provider":"openai","model":"gpt-5.6-terra","model_swap":{"mode":"auto","fallback":"none"},"reasoning":{"mode":"pro"}}`, cursor))
	if code != http.StatusBadRequest || len(target.RecordedRequests()) != 1 {
		t.Fatalf("expected rejected target request: %d %+v", code, body)
	}
	sess, err = f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if sess.Model != "gpt-5.6-sol" {
		t.Fatalf("rollback retained the wrong model: %+v", sess)
	}
	cursor = f.srv.latestDurableResponseIDForSession(t.Context(), f.sessionID)
	code, body = doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"previous_response_id":%q,"input":"try old model","client_message_id":"next-mode"}`, cursor))
	if code != http.StatusOK {
		t.Fatalf("old model continuation: %d %+v", code, body)
	}
	reqs := f.source.RecordedRequests()
	if len(reqs) != 1 || reqs[0].Responses == nil {
		t.Fatalf("missing next provider request options: %d requests", len(reqs))
	}
	if sent := reqs[0].Responses.ReasoningMode; sent != "standard" || sess.ReasoningMode != "standard" {
		t.Fatalf("failed swap changed old model's mode: sqlite=%q, next=%q", sess.ReasoningMode, sent)
	}
}

func TestIdleVoiceAutoSwitchRecordsCanonicalSettingsOnce(t *testing.T) {
	h := liveModelHarness(t)
	pc := h.server.cfgRef.Providers["openai"]
	pc.Model = "gpt-5.4-medium"
	pc.Models = append(pc.Models, "gpt-5.4-medium", "gpt-5.4")
	pc.AllowedModels = append(pc.AllowedModels, "gpt-5.4-medium", "gpt-5.4")
	h.server.cfgRef.Providers["openai"] = pc
	factory := h.server.agentRuntimeFactory
	h.server.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		if req.Model == "" {
			req.Model = "gpt-5.4-medium"
		}
		return factory(ctx, req)
	}
	got := controlModel(t, h, "auto")
	if got.Status != "switched" || got.Current.Model != "gpt-5.4" || got.Current.Effort != "medium" {
		t.Fatalf("auto = %+v", got)
	}
	again := controlModel(t, h, "auto")
	if again.Status != "switched" || again.Current.Model != got.Current.Model || again.Current.Effort != got.Current.Effort {
		t.Fatalf("repeat = %+v", again)
	}
	_, markers := storedSwitches(t, h.store, "model-test")
	sess, err := h.store.Get(t.Context(), "model-test")
	must.NoErr(t, err)
	if len(markers) != 1 || markers[0].ToModel != sess.Model || markers[0].ToEffort != sess.ReasoningEffort {
		t.Fatalf("want one canonical switch to %s/%s, got %+v", sess.Model, sess.ReasoningEffort, markers)
	}
}

type rushCommittedSwitchGate struct {
	*session.SQLiteStore
	committed, release chan struct{}
}

func (s *rushCommittedSwitchGate) AddMessageWithTranscriptRev(ctx context.Context, id string, row *session.Message) (int64, error) {
	rev, err := s.SQLiteStore.AddMessageWithTranscriptRev(ctx, id, row)
	if _, ok := core.ParseModelSwapMarker(row.ToLLMMessage()); ok && err == nil {
		close(s.committed)
		<-s.release
	}
	return rev, err
}

type rushReplacementRequestProvider struct {
	core.Provider
	calls       atomic.Int32
	replacement chan core.Request
}

func (p *rushReplacementRequestProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if p.calls.Add(1) == 2 {
		p.replacement <- req
	}
	return p.Provider.Stream(ctx, req)
}

func TestSteeringRushDuringEffortCommitUsesCommittedEffort(t *testing.T) {
	ctx := t.Context()
	db := sessiontest.New(t)
	store := &rushCommittedSwitchGate{db, make(chan struct{}), make(chan struct{})}
	sess := &session.Session{ID: "rush-race", Provider: "mock", ProviderKey: "mock", Model: "mock-model", ReasoningEffort: "low", Mode: session.ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	tool := &blockingModelSwitchTool{started: make(chan struct{}), release: make(chan struct{})}
	mock := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}).AddToolCall("block", tool.Spec().Name, nil).AddTextResponse("replacement")
	provider := &rushReplacementRequestProvider{Provider: mock, replacement: make(chan core.Request, 1)}
	tools := engine.NewToolRegistry()
	tools.Register(tool)
	rt := &serveRuntime{provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, tools), store: store}
	mgr := newServeSessionManager(time.Minute, 10, nil)
	t.Cleanup(mgr.Close)
	putTestSession(mgr, sess.ID, rt)
	srv := &serveServer{store: store, sessionMgr: mgr, responseRuns: newServeResponseRunManager(), shutdownCh: make(chan struct{})}
	t.Cleanup(func() {
		srv.responseRuns.Close()
		if srv.responseLifecycleCancel != nil {
			srv.responseLifecycleCancel()
			srv.responseLifecycleWG.Wait()
		}
	})
	run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("work")}, core.Request{SessionID: sess.ID, Model: "mock-model", ReasoningEffort: "low", MaxTurns: 4, Tools: []core.ToolSpec{tool.Spec()}}, sess.ID, startResponseRunOptions{firstParty: true, uiSession: true})
	must.NoErr(t, err)
	awaitSwitchSignal(t, tool.started, "tool")
	must.NoErr(t, rt.QueueActiveRunRuntimeSwitch("mock-model", "high"))
	_, _, err = rt.InterruptMessage(ctx, core.UserText("steering"), "steering", "queued-1", nil, interruptDeliverySteer)
	must.NoErr(t, err)
	close(tool.release)
	defer func() {
		select {
		case <-store.release:
		default:
			close(store.release)
		}
	}()
	awaitSwitchSignal(t, store.committed, "marker commit")
	req := webtest.JSON(http.MethodPost, "/v1/sessions/rush-race/steering/rush", fmt.Sprintf(`{"request_id":"rush-steering","expected_response_id":%q,"expected_run_epoch":%d}`, run.id, run.runEpoch))
	webtest.Status(t, webtest.Serve(func(w http.ResponseWriter, r *http.Request) { srv.handleSteeringRush(w, r, sess.ID, "") }, req), http.StatusAccepted)
	close(store.release)
	awaitSwitchSignal(t, run.settled, "source settles")
	replacement := awaitSwitchSignal(t, provider.replacement, "rush replacement request")
	meta, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	_, markers := storedSwitches(t, db, sess.ID)
	if replacement.ReasoningEffort != "high" {
		t.Fatalf("replacement used %q; durable effort=%q, markers=%+v, source recovery=%+v; want high", replacement.ReasoningEffort, meta.ReasoningEffort, markers, recoveredSwitches(run))
	}
}

type rejectFirstBrowserContinuation struct {
	*mockprovider.MockProvider
	first bool
}

func (p *rejectFirstBrowserContinuation) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if !p.first {
		p.first = true
		return nil, errors.New("400 invalid_request: messages contain incompatible reasoning")
	}
	return p.MockProvider.Stream(ctx, req)
}

func TestHandoverRetryUsesTriggeringBrowserToolResult(t *testing.T) {
	helper := mockprovider.NewMockProvider("old").AddTextResponse("handover doc")
	f := newSwapFixture(t, 1, func() core.Provider { return helper })
	target := &rejectFirstBrowserContinuation{MockProvider: mockprovider.NewMockProvider("new").AddTextResponse("used the result")}
	f.candidate.provider, f.candidate.engine = target, engine.NewEngine(target, nil)
	f.source.AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{pendingTestCall("call_old", "webmcp__ping")}})
	const tools = `"tools":[{"type":"function","name":"webmcp__ping","parameters":{"type":"object"}}]`
	cursor := f.srv.latestDurableResponseIDForSession(t.Context(), f.sessionID)
	code, initial := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"previous_response_id":%q,"input":"call a tool","client_message_id":"first-tool",%s}`, cursor, tools))
	if code != 200 {
		t.Fatalf("setup=%d %v", code, initial)
	}
	code, response := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call_old","output":"unique browser answer"}],"client_message_id":"browser-output","provider":"new","model":"new-model","model_swap":{"mode":"auto"},%s}`, initial["id"], tools))
	if code != 200 {
		t.Fatalf("handover=%d %+v", code, response)
	}
	got := target.RecordedRequests()
	if len(got) != 1 {
		t.Fatalf("target retry requests: %d", len(got))
	}
	if active := core.SanitizeToolHistory(got[0].Messages); !switchRequestContainsToolResultText(active, "unique browser answer") {
		t.Fatalf("target handover has no usable browser result after provider sanitization: %+v", active)
	}
}

func switchRequestContainsToolResultText(msgs []core.Message, want string) bool {
	for _, m := range msgs {
		for _, p := range m.Parts {
			if strings.Contains(p.Text, want) || (p.ToolResult != nil && strings.Contains(p.ToolResult.Content, want)) {
				return true
			}
		}
	}
	return false
}

func TestFailedSwitchWithUnknownStoredModelReportsRetainedRuntime(t *testing.T) {
	ctx := t.Context()
	f := newSwapFixture(t, 1, func() core.Provider { return mockprovider.NewMockProvider("old") })
	sess, err := f.store.Get(ctx, f.sessionID)
	must.NoErr(t, err)
	sess.Model = ""
	must.NoErr(t, f.store.Update(ctx, sess))
	req := responsesCreateRequest{Model: "new-model", Provider: "new", ModelSwap: &responsesModelSwapRequest{Mode: "auto", Fallback: "none"}}
	persisted := f.srv.persistedRuntimeSettings(ctx, sess.ID, "old")
	plan := buildResponseModelSwapPlan(req, persisted, responseRequestedRuntime(req, "old"))
	input := []core.Message{core.UserText("test old session without stored model")}
	exec, err := f.srv.beginResponseModelSwap(ctx, sess.ID, plan, input)
	must.NoErr(t, err)
	t.Cleanup(exec.markRolledBack)
	f.run, err = f.srv.startResponseRun(f.candidate, true, false, input, core.Request{SessionID: sess.ID, Model: "new-model"}, sess.ID, startResponseRunOptions{uiSession: true, modelSwap: exec})
	must.NoErr(t, err)
	t.Cleanup(f.srv.responseRuns.Close)
	f.waitSettled(t)
	snapshot := f.run.snapshot()
	_, markers := storedSwitches(t, f.store, sess.ID)
	if snapshot["status"] != "failed" || snapshot["provider"] != "old" || len(markers) != 1 || markers[0].Status != core.ModelSwapFailed || markers[0].FromModel != "old-model" {
		t.Fatalf("expected failed switch to resolve the missing stored model from the retained runtime: state=%v markers=%+v", snapshot, markers)
	}
	rt, _ := f.manager.Get(sess.ID)
	if rt == nil || rt.defaultModel != "old-model" {
		t.Fatalf("previous runtime was not retained: %v", rt)
	}
	if snapshot["model"] != rt.defaultModel {
		t.Fatalf("recovery claims %v/%v, retained runtime is %s/%s", snapshot["provider"], snapshot["model"], rt.providerKey, rt.defaultModel)
	}
}

func TestResponsesHistoryReplacementRetainsEffectiveModelSwitch(t *testing.T) {
	f := newSwapFixture(t, 0, func() core.Provider { return mockprovider.NewMockProvider("old") })
	target := mockprovider.NewMockProvider("new").AddTextResponse("new answer").AddTextResponse("another answer")
	f.candidate.provider, f.candidate.engine = target, engine.NewEngine(target, nil)
	f.start(t)
	f.waitSettled(t)
	_, before := storedSwitches(t, f.store, f.sessionID)
	if len(before) != 1 || before[0].Status != core.ModelSwapSucceeded {
		t.Fatalf("precondition: %+v", before)
	}
	f.srv.cfgRef.DefaultProvider = "new"
	f.srv.agentRuntimeFactory = func(context.Context, serveRuntimeRequest) (*serveRuntime, error) {
		return &serveRuntime{provider: target, providerKey: "new", defaultModel: "new-model", engine: engine.NewEngine(target, nil), store: f.store}, nil
	}
	code, response := doResponsesWithHeader(t, f.srv, `{"input":[{"type":"message","role":"user","content":"original question (edited)"},{"type":"message","role":"assistant","content":"original answer"},{"type":"message","role":"user","content":"switch and start"},{"type":"message","role":"assistant","content":"new answer"},{"type":"message","role":"user","content":"another question"}]}`, f.sessionID)
	if code != 200 {
		t.Fatalf("replacement: %d %+v", code, response)
	}
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	_, after := storedSwitches(t, f.store, f.sessionID)
	if meta.Model != "new-model" || len(after) != 1 || after[0].BoundaryID != before[0].BoundaryID {
		t.Fatalf("after editing first prompt, durable model=%q but history=%+v; before=%+v", meta.Model, after, before)
	}
}

func TestAnonymousRetryAfterIdleVoiceSwitchUsesPromptOnce(t *testing.T) {
	h := liveModelHarness(t)
	rt, _, err := h.server.runtimeForRequest(t.Context(), "model-test")
	must.NoErr(t, err)
	source := mockprovider.NewMockProvider("openai").AddError(errors.New("403 forbidden"))
	rt.provider, rt.engine = source, engine.NewEngine(source, nil)
	prompt := core.UserText("retry this anonymous prompt")
	req := core.Request{SessionID: "model-test"}
	if _, err := rt.Run(t.Context(), true, false, []core.Message{prompt}, req); err == nil {
		t.Fatal("expected original prompt to fail")
	}
	if got := controlModel(t, h, "openai:astra"); got.Status != "switched" {
		t.Fatalf("voice switch: %+v", got)
	}
	rt, ok := h.server.sessionMgr.Get("model-test")
	if !ok {
		t.Fatal("runtime missing")
	}
	target := rt.provider.(*mockprovider.MockProvider)
	must.NoErr(t, must.ErrOf(rt.Run(t.Context(), true, false, []core.Message{prompt}, req)))
	requests := target.RecordedRequests()
	var appearances int
	for _, m := range requests[len(requests)-1].Messages {
		if m.Role == core.RoleUser && core.MessageText(m) == core.MessageText(prompt) {
			appearances++
		}
	}
	rows, _ := storedSwitches(t, h.store, "model-test")
	var stored int
	for _, row := range rows {
		if row.Role == core.RoleUser && row.TextContent == core.MessageText(prompt) {
			stored++
		}
	}
	if appearances != 1 || stored != 1 {
		t.Fatalf("retry prompt appears %d times in provider context and %d in stored history; want one", appearances, stored)
	}
}

func TestIdleVoiceSwitchPreservesRedo(t *testing.T) {
	h := liveModelHarness(t)
	ctx := t.Context()
	reply := session.NewMessage("model-test", core.AssistantText("answer to restore"), -1)
	must.NoErr(t, h.store.AddMessage(ctx, "model-test", reply))
	state, err := h.store.TranscriptMutationState(ctx, "model-test")
	must.NoErr(t, err)
	rr := requestServeUndoRedo(t, h.server, "model-test", "undo", state)
	if rr.Code != 200 {
		t.Fatalf("undo = %d %s", rr.Code, rr.Body)
	}
	if got := controlModel(t, h, "openai:astra"); got.Status != "switched" {
		t.Fatalf("voice switch: %+v", got)
	}
	state, err = h.store.TranscriptMutationState(ctx, "model-test")
	must.NoErr(t, err)
	rr = requestServeUndoRedo(t, h.server, "model-test", "redo", state)
	if rr.Code != 200 {
		t.Fatalf("redo after voice switch = %d %s", rr.Code, rr.Body)
	}
	rows, switches := storedSwitches(t, h.store, "model-test")
	if len(rows) != 3 || rows[1].ID != reply.ID || len(switches) != 1 {
		t.Fatalf("redo did not restore prior turn and retain the voice switch: %+v", rows)
	}
}
