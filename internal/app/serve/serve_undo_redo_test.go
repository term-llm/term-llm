package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

type undoRedoResetProvider struct {
	*mockprovider.MockProvider
	resets int
}

func (p *undoRedoResetProvider) ResetConversation() { p.resets++ }

func newServeUndoRedoTest(t *testing.T) (*serveServer, *session.SQLiteStore, *serveRuntime, *undoRedoResetProvider, string) {
	t.Helper()
	store := sessiontest.New(t)
	sessionID := session.NewID()
	must.NoErr(t, store.Create(context.Background(), &session.Session{ID: sessionID, Provider: "mock", ProviderKey: "mock", Model: "mock", Mode: session.ModeChat}))
	provider := &undoRedoResetProvider{MockProvider: mockprovider.NewMockProvider("mock")}
	rt := &serveRuntime{
		provider:         provider,
		providerKey:      "mock",
		engine:           engine.NewEngine(provider, nil),
		store:            store,
		historyPersisted: true,
	}
	rt.Touch()
	mgr := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) { return rt, nil })
	t.Cleanup(mgr.Close)
	must.NoErr(t, must.ErrOf(mgr.GetOrCreate(context.Background(), sessionID)))
	srv := &serveServer{store: store, sessionMgr: mgr, responseRuns: newServeResponseRunManager()}
	t.Cleanup(func() { srv.responseRuns.Close() })
	return srv, store, rt, provider, sessionID
}

func addServeUndoRedoMessage(t *testing.T, store *session.SQLiteStore, sessionID string, msg core.Message) session.Message {
	t.Helper()
	stored := session.NewMessage(sessionID, msg, -1)
	must.NoErr(t, store.AddMessage(context.Background(), sessionID, stored))
	return *stored
}

func requestServeUndoRedo(t *testing.T, srv *serveServer, sessionID, operation string, state session.TranscriptMutationState) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(sessionUndoRedoRequest{ExpectedRev: state.Rev, ExpectedHeadID: state.HeadID})
	rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPost, "/v1/sessions/"+sessionID+"/runtime/"+operation, string(body)))
	return rr
}

func TestServeUndoRedoShrinksRestoresAndResetsRuntime(t *testing.T) {
	srv, store, rt, provider, sessionID := newServeUndoRedoTest(t)
	first := addServeUndoRedoMessage(t, store, sessionID, core.UserText("first"))
	second := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("answer"))
	third := addServeUndoRedoMessage(t, store, sessionID, core.UserText("restore me"))
	fourth := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("latest answer"))
	rt.history = []core.Message{first.ToLLMMessage(), second.ToLLMMessage(), third.ToLLMMessage(), fourth.ToLLMMessage()}
	must.NoErr(t, store.SaveProviderState(context.Background(), sessionID, "mock", []byte(`{"continuation":true}`)))
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	webtest.Status(t, rr, http.StatusOK, "undo")
	var payload struct {
		Rev      int64  `json:"rev"`
		HeadID   int64  `json:"head_id"`
		UserText string `json:"user_text"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
	if payload.UserText != "restore me" || len(rt.history) != 2 {
		t.Fatalf("undo payload/history = %#v len=%d", payload, len(rt.history))
	}
	if provider.resets != 1 || !rt.historyPersisted {
		t.Fatalf("runtime reset count=%d persisted=%v", provider.resets, rt.historyPersisted)
	}
	providerState, err := store.LoadProviderState(context.Background(), sessionID, "mock")
	if err != nil || len(providerState) != 0 {
		t.Fatalf("provider state = %q err=%v", providerState, err)
	}
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 2 {
		t.Fatalf("messages after undo len=%d err=%v", len(messages), err)
	}

	rr = requestServeUndoRedo(t, srv, sessionID, "redo", session.TranscriptMutationState{Rev: payload.Rev, HeadID: payload.HeadID})
	webtest.Status(t, rr, http.StatusOK, "redo")
	messages, err = store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 4 {
		t.Fatalf("messages after redo len=%d err=%v", len(messages), err)
	}
	if messages[2].ID != third.ID || messages[3].ID != fourth.ID || len(rt.history) != 4 {
		t.Fatalf("redo did not restore exact suffix/runtime: %#v history=%d", messages, len(rt.history))
	}
	if provider.resets != 2 {
		t.Fatalf("provider reset count after redo = %d", provider.resets)
	}
}

func TestServeRedoUsesRefreshedHeadAfterCompaction(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	ctx := context.Background()
	prompt := core.UserText("retained prompt")
	answer := core.AssistantText("retained answer")
	addServeUndoRedoMessage(t, store, sessionID, prompt)
	addServeUndoRedoMessage(t, store, sessionID, answer)
	tailPrompt := session.NewMessage(sessionID, prompt, -1)
	tailAnswer := session.NewMessage(sessionID, answer, -1)
	tailPrompt.CompactionTail, tailAnswer.CompactionTail = true, true
	summary := session.NewMessage(sessionID, core.UserText(compactedTranscriptSummary), -1)
	must.NoErr(t, store.CompactMessages(ctx, sessionID, []session.Message{*summary, *tailPrompt, *tailAnswer}))
	restoredPrompt := addServeUndoRedoMessage(t, store, sessionID, core.UserText("after compaction"))
	restoredAnswer := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("post-compaction reply"))

	refresh := func() transcriptBodiesResponse {
		t.Helper()
		url := "/v1/sessions?selected_only=1&include_transcript=1&include_widget_status=1&selected_session=" + sessionID
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, url, nil))
		webtest.Status(t, rr, http.StatusOK, "refresh selected session")
		var payload struct {
			Transcript *transcriptStartupSideload `json:"selected_transcript"`
		}
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
		if payload.Transcript == nil || len(payload.Transcript.Bodies.Messages) == 0 {
			t.Fatal("selected session is missing transcript bodies")
		}
		return payload.Transcript.Bodies
	}
	// The Web client takes the latest durable source row, even if it is hidden.
	mutate := func(operation string, bodies transcriptBodiesResponse) {
		t.Helper()
		head := bodies.Messages[len(bodies.Messages)-1]
		state := session.TranscriptMutationState{Rev: bodies.Rev, HeadID: head.ID}
		webtest.Status(t, requestServeUndoRedo(t, srv, sessionID, operation, state), http.StatusOK, operation)
	}
	mutate("undo", refresh())
	undone := refresh()
	_, hidden := splitCompactedBodies(t, undone.Messages)
	if hidden != 1 {
		t.Fatalf("refreshed transcript carries %d hidden copies, want 1", hidden)
	}
	if len(undone.Messages[len(undone.Messages)-1].Parts) != 0 {
		t.Fatal("hidden head leaked its duplicate body")
	}
	mutate("redo", undone)

	bodies := refresh().Messages
	if len(bodies) < 2 || bodies[len(bodies)-2].ID != restoredPrompt.ID || bodies[len(bodies)-1].ID != restoredAnswer.ID {
		t.Fatalf("redo did not restore the exact post-compaction turn: %+v", bodies)
	}
}

func TestServeUndoRedoSequentialCommandsRestoreTurnsInLIFOOrder(t *testing.T) {
	srv, store, rt, provider, sessionID := newServeUndoRedoTest(t)
	turnB := addServeUndoRedoMessage(t, store, sessionID, core.UserText("turn B"))
	answerB := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("answer B"))
	turnA := addServeUndoRedoMessage(t, store, sessionID, core.UserText("turn A"))
	answerA := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("answer A"))
	rt.history = []core.Message{turnB.ToLLMMessage(), answerB.ToLLMMessage(), turnA.ToLLMMessage(), answerA.ToLLMMessage()}
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	type mutationPayload struct {
		Rev      int64  `json:"rev"`
		HeadID   int64  `json:"head_id"`
		UserText string `json:"user_text"`
	}
	mutate := func(operation string) mutationPayload {
		t.Helper()
		rr := requestServeUndoRedo(t, srv, sessionID, operation, state)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status/body = %d %s", operation, rr.Code, rr.Body.String())
		}
		var payload mutationPayload
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
		state = session.TranscriptMutationState{Rev: payload.Rev, HeadID: payload.HeadID}
		return payload
	}

	if payload := mutate("undo"); payload.UserText != "turn A" || len(rt.history) != 2 {
		t.Fatalf("first undo payload=%+v history=%d", payload, len(rt.history))
	}
	if payload := mutate("undo"); payload.UserText != "turn B" || len(rt.history) != 0 {
		t.Fatalf("second undo payload=%+v history=%d", payload, len(rt.history))
	}
	mutate("redo")
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 2 || messages[0].ID != turnB.ID || messages[1].ID != answerB.ID || len(rt.history) != 2 {
		t.Fatalf("first redo messages=%#v history=%d err=%v", messages, len(rt.history), err)
	}
	mutate("redo")
	messages, err = store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 4 || messages[2].ID != turnA.ID || messages[3].ID != answerA.ID || len(rt.history) != 4 {
		t.Fatalf("second redo messages=%#v history=%d err=%v", messages, len(rt.history), err)
	}
	if provider.resets != 4 {
		t.Fatalf("provider resets=%d, want one per sequential mutation", provider.resets)
	}
}

func TestServeUndoRejectsActiveWorkAndStaleClient(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	addServeUndoRedoMessage(t, store, sessionID, core.UserText("prompt"))
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	srv.responseRuns.setActiveRun(sessionID, "resp_active")
	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "work is active") {
		t.Fatalf("active status/body = %d %s", rr.Code, rr.Body.String())
	}
	srv.responseRuns.clearActiveRun(sessionID, "resp_active")

	stale := state
	stale.HeadID++
	rr = requestServeUndoRedo(t, srv, sessionID, "undo", stale)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "transcript changed") {
		t.Fatalf("stale status/body = %d %s", rr.Code, rr.Body.String())
	}
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("stale request mutated transcript len=%d err=%v", len(messages), err)
	}
}

func TestServeUndoRejectsForeignProcessTurn(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	addServeUndoRedoMessage(t, store, sessionID, core.UserText("prompt"))
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	// A terminal process holds the durable turn lease; nothing is active in this
	// server's memory.
	lease, err := store.AdmitResponseRun(context.Background(), session.ResponseRunAdmission{ResponseID: "tui_turn",
		SessionID: sessionID, RunEpoch: 1, OwnerInstanceID: "tui-owner", StartedAt: time.Now(), LeaseDuration: time.Minute})
	must.NoErr(t, err)
	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "work is active") {
		t.Fatalf("foreign turn status/body = %d %s", rr.Code, rr.Body.String())
	}
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("foreign turn mutated transcript len=%d err=%v", len(messages), err)
	}

	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(context.Background(), session.ResponseRunTerminal{ResponseID: "tui_turn",
		OwnerInstanceID: "tui-owner", FencingToken: lease.FencingToken, Outcome: session.ResponseRunCompleted})))
	webtest.Status(t, requestServeUndoRedo(t, srv, sessionID, "undo", state), http.StatusOK, "undo after released turn")
}

func TestServeUndoWorksWithoutCachedRuntimeOrRuntimeFactory(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	addServeUndoRedoMessage(t, store, sessionID, core.UserText("storage only"))
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	factoryCalls := 0
	srv.sessionMgr.mu.Lock()
	delete(srv.sessionMgr.sessions, sessionID)
	srv.sessionMgr.factory = func(context.Context) (*serveRuntime, error) {
		factoryCalls++
		return nil, context.Canceled
	}
	srv.sessionMgr.mu.Unlock()

	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	webtest.Status(t, rr, http.StatusOK, "storage-only undo")
	if factoryCalls != 0 {
		t.Fatalf("runtime factory called %d times, want 0", factoryCalls)
	}
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	if err != nil || len(messages) != 0 {
		t.Fatalf("storage-only undo messages=%d err=%v", len(messages), err)
	}
}

func TestServeUndoReportsAttachmentsOmitted(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	message := core.UserText("describe this")
	message.Parts = append(message.Parts, core.Part{Type: core.PartFile, Text: "file contents"})
	addServeUndoRedoMessage(t, store, sessionID, message)
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	webtest.Status(t, rr, http.StatusOK, "undo")
	var payload struct {
		AttachmentsOmitted bool   `json:"attachments_omitted"`
		UserText           string `json:"user_text"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
	if !payload.AttachmentsOmitted || payload.UserText != "describe this" {
		t.Fatalf("payload = %s, want text-only composer value with attachment warning flag", rr.Body.String())
	}
}
