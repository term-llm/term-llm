package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func TestResponsesBranchCreatesChildAndContinuesWithoutChangingSource(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err)
	defer store.Close()
	const sourceID = "serve-branch-source"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", ProviderKey: "mock", Model: "mock-model", Status: session.StatusActive}))
	must.NoErr(t, store.ReplaceMessages(ctx, sourceID, []session.Message{
		*session.NewMessage(sourceID, core.UserText("first"), -1),
		*session.NewMessage(sourceID, core.AssistantText("first answer"), -1),
		*session.NewMessage(sourceID, core.UserText("second"), -1),
		*session.NewMessage(sourceID, core.AssistantText("second answer"), -1),
	}))
	seed, _ := store.GetMessages(ctx, sourceID, 0, 0)
	anchorID := durableResponseIDForMessageID(seed[1].ID)
	mutationStore := store.(session.TranscriptUndoRedoStore)
	state, err := mutationStore.TranscriptMutationState(ctx, sourceID)
	must.NoErr(t, err)

	provider := mockprovider.NewMockProvider("mock").
		AddTurn(mockprovider.MockTurn{Text: "- The second attempt discovered a parser edge case.", Usage: core.Usage{InputTokens: 19, OutputTokens: 7}}).
		AddTextResponse("alternate answer")
	manager := newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
		engine := engine.NewEngine(provider, nil)
		rt := &serveRuntime{provider: provider, engine: engine, store: store, defaultModel: "mock-model"}
		rt.Touch()
		return rt, nil
	})
	defer manager.Close()
	must.NoErr(t, must.ErrOf(manager.GetOrCreate(ctx, sourceID)))
	srv := &serveServer{sessionMgr: manager, store: store}
	body := fmt.Sprintf(`{"input":"alternate question","stream":true,"previous_response_id":%q,"branch":true,"branch_context":{"mode":"notes"},"expected_rev":%d,"idempotency_key":"branch-request"}`, anchorID, state.Rev)
	req := webtest.JSON(http.MethodPost, "/v1/responses", body)
	req.Header.Set("session_id", sourceID)
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)
	childID := strings.TrimSpace(rr.Header().Get("x-session-id"))
	if childID == "" || childID == sourceID {
		t.Fatalf("x-session-id = %q", childID)
	}
	sourceMessages, _ := store.GetMessages(ctx, sourceID, 0, 0)
	if len(sourceMessages) != 4 || sourceMessages[3].TextContent != "second answer" {
		t.Fatalf("source changed: %#v", sourceMessages)
	}
	updatedSource, err := store.Get(ctx, sourceID)
	if err != nil || updatedSource.InputTokens != 19 || updatedSource.OutputTokens != 7 {
		t.Fatalf("path-note helper usage not attributed to source: session=%#v err=%v", updatedSource, err)
	}
	childMessages, _ := store.GetMessages(ctx, childID, 0, 0)
	if len(childMessages) != 5 {
		t.Fatalf("child messages = %#v", childMessages)
	}
	if got, want := strings.TrimSpace(rr.Header().Get("x-branch-anchor-id")), durableResponseIDForMessageID(childMessages[1].ID); got != want {
		t.Fatalf("x-branch-anchor-id = %q, want copied child anchor %q", got, want)
	}
	want := []string{"first", "first answer", "", "alternate question", "alternate answer"}
	for i := range want {
		if i == 2 {
			if _, ok := childMessages[i].PathNoteProvenance(); !ok || !strings.Contains(childMessages[i].PathNoteDisplayText(), "parser edge case") {
				t.Fatalf("child path note = %#v", childMessages[i])
			}
			continue
		}
		if childMessages[i].TextContent != want[i] {
			t.Fatalf("child message %d = %q, want %q", i, childMessages[i].TextContent, want[i])
		}
	}
	if len(provider.Requests) != 2 {
		t.Fatalf("provider requests = %d, want notes + response", len(provider.Requests))
	}
	providerTexts := make([]string, 0, len(provider.Requests[1].Messages))
	for _, message := range provider.Requests[1].Messages {
		if text := strings.TrimSpace(core.MessageText(message)); text != "" {
			providerTexts = append(providerTexts, text)
		}
	}
	joinedProviderText := strings.Join(providerTexts, "|")
	for _, wantText := range []string{"first", "first answer", "[Path Notes]", "parser edge case", "alternate question"} {
		if !strings.Contains(joinedProviderText, wantText) {
			t.Fatalf("provider copied prefix/path notes/input missing %q: %q", wantText, joinedProviderText)
		}
	}

	// Retrying the same streamed branch request must resolve to the same child
	// and replay the existing response run instead of calling the provider again.
	retryReq := webtest.JSON(http.MethodPost, "/v1/responses", body)
	retryReq.Header.Set("session_id", sourceID)
	retryRR := webtest.Serve(srv.handleResponses, retryReq)
	webtest.Status(t, retryRR, http.StatusOK, "retry")
	if retryChildID := strings.TrimSpace(retryRR.Header().Get("x-session-id")); retryChildID != childID {
		t.Fatalf("retry x-session-id = %q, want %q", retryChildID, childID)
	}
	if len(provider.Requests) != 2 {
		t.Fatalf("provider requests after retry = %d, want 2", len(provider.Requests))
	}
	updatedSource, _ = store.Get(ctx, sourceID)
	if updatedSource.InputTokens != 19 || updatedSource.OutputTokens != 7 {
		t.Fatalf("retry duplicated helper usage: %#v", updatedSource)
	}
	retryMessages, _ := store.GetMessages(ctx, childID, 0, 0)
	if len(retryMessages) != len(childMessages) {
		t.Fatalf("child messages after retry = %d, want %d", len(retryMessages), len(childMessages))
	}

	treeRR := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+childID+"/tree", nil))
	webtest.Status(t, treeRR, http.StatusOK, "tree")
	var tree session.BranchTree
	must.NoErr(t, json.Unmarshal(treeRR.Body.Bytes(), &tree))
	if tree.RootSessionID != sourceID || tree.ActiveSessionID != childID || len(tree.Nodes) != 2 || tree.PathCount != 2 {
		t.Fatalf("tree = %#v", tree)
	}
}

type branchCheckpointProvider struct {
	*mockprovider.MockProvider
	readCheckpoint func()
}

func (p branchCheckpointProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.readCheckpoint()
	return p.MockProvider.Stream(ctx, req)
}

func TestResponsesTipBranchSeedsContextEstimateBeforeFirstTurn(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	const sourceID = "serve-tip-branch-source"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", ProviderKey: "mock", Model: "mock-model"}))
	for _, msg := range []core.Message{core.UserText("question"), core.AssistantText("answer")} {
		must.NoErr(t, store.AddMessage(ctx, sourceID, session.NewMessage(sourceID, msg, -1)))
	}
	seed, err := store.GetMessages(ctx, sourceID, 0, 0)
	must.NoErr(t, err)
	want := [2]int{8400, 2}
	must.NoErr(t, store.UpdateContextEstimate(ctx, sourceID, want[0], want[1], 32000))

	atStream := make(chan [2]int, 1)
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		var eng *engine.Engine
		provider := branchCheckpointProvider{
			MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("follow-up answer"),
			readCheckpoint: func() {
				total, count := eng.ContextEstimateBaseline()
				atStream <- [2]int{total, count}
			},
		}
		eng = engine.NewEngine(provider, nil)
		return &serveRuntime{provider: provider, engine: eng, store: store, defaultModel: "mock-model"}, nil
	})
	defer manager.Close()
	srv := &serveServer{sessionMgr: manager, store: store}
	body := fmt.Sprintf(`{"input":"follow-up","previous_response_id":%q,"branch":true}`, durableResponseIDForMessageID(seed[1].ID))
	rr := webtest.Serve(srv.handleResponses, webtest.JSON(http.MethodPost, "/v1/responses", body))
	webtest.Status(t, rr, http.StatusOK)
	select {
	case got := <-atStream:
		if got != want {
			t.Fatalf("engine checkpoint at provider Stream = %v, want %v", got, want)
		}
	default:
		t.Fatal("provider did not observe the first branch turn")
	}
}

func TestPrepareBranchPathNoteOnceSurvivesCancellationAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err)
	defer store.Close()
	const sourceID = "deduplicated-path-notes"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", ProviderKey: "mock", Model: "mock-model"}))
	must.NoErr(t, store.ReplaceMessages(ctx, sourceID, []session.Message{
		*session.NewMessage(sourceID, core.UserText("anchor"), -1),
		*session.NewMessage(sourceID, core.AssistantText("important later finding"), -1),
	}))
	messages, _ := store.GetMessages(ctx, sourceID, 0, 0)
	mock := mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{
		Text:  "- Keep the later finding.",
		Usage: core.Usage{InputTokens: 11, OutputTokens: 4},
	})
	provider := newGatedFirstTurnProvider(mock)
	t.Cleanup(func() {
		select {
		case <-provider.release:
		default:
			close(provider.release)
		}
	})
	srv := &serveServer{
		store: store,
		pathNotesProviderFactory: func(_, _ string) (core.Provider, error) {
			return provider, nil
		},
	}
	type result struct {
		note    *session.BranchPathNote
		status  int
		message string
		release func()
	}
	call := func(callCtx context.Context) result {
		note, status, message, _, release := srv.prepareBranchPathNoteOnce(callCtx, sourceID, messages[0].ID, "same-request", &responsesBranchContextRequest{Mode: "notes"})
		return result{note: note, status: status, message: message, release: release}
	}

	requestCtx, cancelRequest := context.WithCancel(ctx)
	ownerDone := make(chan result, 1)
	go func() { ownerDone <- call(requestCtx) }()
	select {
	case <-provider.entered:
	case <-time.After(time.Second):
		t.Fatal("path-note helper did not start")
	}
	_, mismatchStatus, _, _, mismatchRelease := srv.prepareBranchPathNoteOnce(ctx, sourceID, messages[0].ID, "same-request", &responsesBranchContextRequest{Mode: "focused", Focus: "different"})
	mismatchRelease()
	if mismatchStatus != http.StatusConflict {
		t.Fatalf("mismatched in-flight request status = %d, want conflict", mismatchStatus)
	}
	cancelRequest()
	waiterDone := make(chan result, 1)
	go func() { waiterDone <- call(ctx) }()
	close(provider.release)
	waiter := <-waiterDone
	owner := <-ownerDone
	defer owner.release()
	defer waiter.release()

	if owner.status != 0 || waiter.status != 0 || owner.note == nil || waiter.note == nil || owner.note.Text != waiter.note.Text {
		t.Fatalf("shared results owner=%#v waiter=%#v", owner, waiter)
	}
	if got := len(mock.RecordedRequests()); got != 1 {
		t.Fatalf("provider requests = %d, want one shared helper call", got)
	}
	updated, err := store.Get(ctx, sourceID)
	if err != nil || updated.InputTokens != 11 || updated.OutputTokens != 4 {
		t.Fatalf("detached helper usage = %#v, %v", updated, err)
	}
}

func TestResponsesBranchKeepsStaleAndHeaderConflictSemantics(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	const sourceID = "serve-branch-conflict"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", Model: "mock", Status: session.StatusActive}))
	must.NoErr(t, store.ReplaceMessages(ctx, sourceID, []session.Message{
		*session.NewMessage(sourceID, core.UserText("one"), -1),
		*session.NewMessage(sourceID, core.AssistantText("one answer"), -1),
		*session.NewMessage(sourceID, core.UserText("two"), -1),
	}))
	messages, _ := store.GetMessages(ctx, sourceID, 0, 0)
	staleID := durableResponseIDForMessageID(messages[0].ID)
	srv := &serveServer{store: store}

	request := func(body, header string) *httptest.ResponseRecorder {
		req := webtest.JSON(http.MethodPost, "/v1/responses", body)
		if header != "" {
			req.Header.Set("session_id", header)
		}
		rr := webtest.Serve(srv.handleResponses, req)
		return rr
	}
	withoutBranch := request(fmt.Sprintf(`{"input":"next","previous_response_id":%q}`, staleID), sourceID)
	if withoutBranch.Code != http.StatusConflict || !strings.Contains(withoutBranch.Body.String(), "stale") {
		t.Fatalf("ordinary stale response = %d %s", withoutBranch.Code, withoutBranch.Body.String())
	}
	withWrongHeader := request(fmt.Sprintf(`{"input":"next","previous_response_id":%q,"branch":true}`, staleID), "other")
	if withWrongHeader.Code != http.StatusConflict || !strings.Contains(withWrongHeader.Body.String(), "conflicts") {
		t.Fatalf("branch header conflict = %d %s", withWrongHeader.Code, withWrongHeader.Body.String())
	}
}

func TestResponsesBranchSupportsEmptyAnchorAndRequiresAnchorField(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	const sourceID = "serve-empty-branch-source"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", ProviderKey: "mock", Model: "mock-model", Status: session.StatusActive}))
	must.NoErr(t, store.AddMessage(ctx, sourceID, session.NewMessage(sourceID, core.UserText("source stays here"), -1)))

	provider := mockprovider.NewMockProvider("mock").AddTextResponse("fresh answer")
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		runtime := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), store: store, defaultModel: "mock-model"}
		runtime.Touch()
		return runtime, nil
	})
	defer manager.Close()
	srv := &serveServer{sessionMgr: manager, store: store}

	missingReq := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"fresh question","stream":true,"branch":true}`)
	missingReq.Header.Set("session_id", sourceID)
	missing := webtest.Serve(srv.handleResponses, missingReq)
	if missing.Code != http.StatusBadRequest || !strings.Contains(missing.Body.String(), "requires previous_response_id") {
		t.Fatalf("missing anchor status/body = %d %s", missing.Code, missing.Body.String())
	}

	req := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"fresh question","stream":true,"previous_response_id":"resp_msg_0","branch":true,"idempotency_key":"empty-branch"}`)
	req.Header.Set("session_id", sourceID)
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK, "empty branch")
	childID := strings.TrimSpace(rr.Header().Get("x-session-id"))
	if childID == "" || childID == sourceID {
		t.Fatalf("empty branch child ID = %q", childID)
	}
	if got := rr.Header().Get("x-branch-anchor-id"); got != "" {
		t.Fatalf("empty branch copied anchor header = %q, want empty", got)
	}
	childMessages, err := store.GetMessages(ctx, childID, 0, 0)
	must.NoErr(t, err)
	if len(childMessages) != 2 || childMessages[0].TextContent != "fresh question" || childMessages[1].TextContent != "fresh answer" {
		t.Fatalf("empty branch messages = %#v", childMessages)
	}
	sourceMessages, _ := store.GetMessages(ctx, sourceID, 0, 0)
	if len(sourceMessages) != 1 || sourceMessages[0].TextContent != "source stays here" {
		t.Fatalf("empty branch changed source = %#v", sourceMessages)
	}
}

func TestResponsesBranchRejectsActiveSourceBeforeCopy(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err)
	defer store.Close()
	const sourceID = "serve-active-branch-source"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sourceID, Provider: "mock", Model: "mock", Status: session.StatusActive}))
	must.NoErr(t, store.AddMessage(ctx, sourceID, session.NewMessage(sourceID, core.AssistantText("durable answer"), -1)))
	messages, _ := store.GetMessages(ctx, sourceID, 0, 0)

	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	runtime := &serveRuntime{}
	active := &runtimeInterruptState{cancel: func() {}, done: make(chan struct{})}
	close(active.done)
	runtime.setActiveInterrupt(active)
	defer runtime.clearActiveInterrupt(active)
	putTestSession(manager, sourceID, runtime)
	srv := &serveServer{sessionMgr: manager, store: store}

	body := fmt.Sprintf(`{"input":"alternate","stream":true,"previous_response_id":%q,"branch":true}`, durableResponseIDForMessageID(messages[0].ID))
	req := webtest.JSON(http.MethodPost, "/v1/responses", body)
	req.Header.Set("session_id", sourceID)
	rr := webtest.Serve(srv.handleResponses, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "source work is active") {
		t.Fatalf("active source status/body = %d %s", rr.Code, rr.Body.String())
	}
	tree, err := store.(session.ConversationBranchStore).GetBranchTree(ctx, sourceID)
	if err != nil || len(tree.Nodes) != 1 {
		t.Fatalf("active source created a branch: %#v, %v", tree, err)
	}
}

func TestBranchStreamingModeIsFirstPartyOnly(t *testing.T) {
	if _, ok := parseDurableResponseMessageID("resp_msg_0"); ok {
		t.Fatal("ordinary continuation parser accepted branch-only empty anchor")
	}
	if id, ok := parseBranchDurableResponseMessageID("resp_msg_0"); !ok || id != 0 {
		t.Fatalf("branch empty anchor parse = %d/%v", id, ok)
	}
	external := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	external.Header.Set("Idempotency-Key", "header-key")
	if branchUsesFirstPartyUIStream(external, true) {
		t.Fatal("external branch request selected first-party UI streaming")
	}
	if got := responseRunIdempotencyKey(external, responsesCreateRequest{IdempotencyKey: "unrelated-body-key"}); got != "header-key" {
		t.Fatalf("non-branch run idempotency key = %q, want header-key", got)
	}
	if got := responseRunIdempotencyKey(external, responsesCreateRequest{Branch: true, IdempotencyKey: "branch-body-key"}); got != "branch-body-key" {
		t.Fatalf("branch run idempotency key = %q, want branch-body-key", got)
	}
	firstParty := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	firstParty.Header.Set("X-Term-LLM-UI-Version", "test")
	if !branchUsesFirstPartyUIStream(firstParty, true) {
		t.Fatal("first-party branch request did not select UI streaming")
	}
	if branchUsesFirstPartyUIStream(firstParty, false) {
		t.Fatal("ordinary first-party request was mislabeled as a branch stream")
	}
}

func TestSessionMessageEntriesExposeOnlyMarkedDeveloperPathNotes(t *testing.T) {
	marked := session.NewPathNoteMessage("child", "- Useful finding.", core.PathNoteProvenance{SourceSessionID: "source", AnchorMessageID: 4}, 2)
	marked.ID = 9
	entries := (&serveServer{}).sessionMessageEntries([]session.Message{
		*session.NewMessage("child", core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "secret platform prompt"}}}, 1),
		*marked,
	})
	if len(entries) != 1 || entries[0].Role != "path-note" || len(entries[0].Parts) != 1 {
		t.Fatalf("entries = %#v", entries)
	}
	part := entries[0].Parts[0]
	if part.Type != "path_note" || part.Text != "- Useful finding." || part.PathNote == nil || part.PathNote.SourceSessionID != "source" {
		t.Fatalf("path note part = %#v", part)
	}
}

func TestDurableContinuationReplaysOnlyOriginalSubmission(t *testing.T) {
	ctx := t.Context()
	store := sessiontest.New(t)
	const sid = "retry-continuation"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sid, Provider: "mock", Model: "mock", Status: session.StatusActive}))
	must.NoErr(t, store.AddMessage(ctx, sid, session.NewMessage(sid, core.AssistantText("Ready"), -1)))
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("Delivered")
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		return &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), store: store, defaultModel: "mock"}, nil
	})
	defer manager.Close()
	srv := &serveServer{sessionMgr: manager, store: store}
	defer srv.ensureResponseRuns().Close()
	cursor := srv.latestDurableResponseIDForSession(ctx, sid)
	send := func(input, key string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"stream":true,"input":%q,"previous_response_id":%q}`, input, cursor)
		req := webtest.JSON(http.MethodPost, "/v1/responses", body)
		req.Header.Set("session_id", sid)
		req.Header.Set("Idempotency-Key", key)
		return webtest.Serve(srv.handleResponses, req)
	}
	first := send("Continue", "first")
	webtest.Status(t, first, http.StatusOK)
	if latest := srv.latestDurableResponseIDForSession(ctx, sid); latest == cursor || latest == "" {
		t.Fatalf("original submission did not advance cursor: %s", latest)
	}
	retry := send("Continue", "first")
	webtest.Status(t, retry, http.StatusOK)
	if id := retry.Header().Get("x-response-id"); id == "" || id != first.Header().Get("x-response-id") || !strings.Contains(retry.Body.String(), "response.completed") {
		t.Fatalf("did not replay original response: %s", retry.Body)
	}
	webtest.Status(t, send("Different", "first"), http.StatusConflict)
	webtest.Status(t, send("Continue", "new"), http.StatusConflict)
	if n := len(provider.RecordedRequests()); n != 1 {
		t.Fatalf("provider ran %d times", n)
	}
}
