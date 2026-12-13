package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type sideSessionProvider struct {
	*mockprovider.MockProvider
	release chan struct{}
}

func (p *sideSessionProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	select {
	case <-p.release:
		return p.MockProvider.Stream(ctx, req)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStartSideNewSessionIndependentWebTurn(t *testing.T) {
	h := newVoiceNewSessionHarness(t, "source", "reviewer")
	s := h.server
	t.Cleanup(s.sessionMgr.Close)
	t.Cleanup(s.ensureResponseRuns().Close)
	s.cfg.identityHeader = "Remote-User"
	s.cfgRef.Providers = map[string]config.ProviderConfig{"work-claude": {Type: "claude-bin"}}
	s.providerCreds.Detect = func(string) bool { return false }
	project := h.project(t, "Web")
	h.conversation(t, &session.Session{
		ID: "source", Origin: session.OriginWeb, Agent: "reviewer", ProjectID: project.ID, CWD: project.CanonicalDir,
		Provider: "Claude", ProviderKey: "work-claude", Model: "opus", ReasoningEffort: "high",
		ModelPolicy: modelpolicy.Policy{}.With("reviewer", []string{"work-claude:opus"}),
	})
	addDirectoryMessage(t, h.store, "source", "private parent history")
	s.approvalDefault = tools.ModeAuto
	parent, err := s.sessionMgr.GetOrCreate(t.Context(), "source")
	if err != nil {
		t.Fatal(err)
	}
	parent.approvalDefault = tools.ModePrompt
	p := &sideSessionProvider{mockprovider.NewMockProvider("work-claude").AddTextResponse("answer"), make(chan struct{})}
	var prepared serveRuntimeRequest
	s.agentRuntimeFactory = func(_ context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		prepared = req
		return &serveRuntime{agentName: req.Agent, provider: p, providerKey: req.Provider, defaultModel: req.Model, engine: engine.NewEngine(p, nil)}, nil
	}
	sideProvider := mockprovider.NewMockProvider("mock").AddTextResponse(`{"title":"New work","prompt":"only this prompt"}`)
	parent.sideProviderFactory = func(_, _ string) (core.Provider, error) { return sideProvider, nil }
	parent.refreshSideQuestionSnapshot(parent.sideQuestionReplayBoundary([]core.Message{core.UserText("private parent history")}))
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/source/side-question", strings.NewReader(`{"question":"explore this","action":"start"}`))
	req.Header.Set("Remote-User", "alice")
	rr := httptest.NewRecorder()
	s.auth(s.handleSideQuestion)(rr, req)
	close(p.release)
	view := parent.sideQuestion.View()
	if rr.Code != 200 || len(view.History) != 1 || view.History[0].Receipt == nil || strings.Contains(rr.Body.String(), "only this prompt") {
		t.Fatalf("invalid side response: %d %s", rr.Code, rr.Body.String())
	}
	receipt := view.History[0].Receipt
	id := receipt.SessionID
	encoded, _ := json.Marshal(receipt)
	if id == "" || id == "source" || receipt.Status != "started" || !strings.Contains(rr.Body.String(), string(encoded)) || len(sideProvider.RecordedRequests()) != 1 {
		t.Fatalf("bad receipt: %s, SSE %q", encoded, rr.Body.String())
	}
	if prepared.approvalMode == nil || *prepared.approvalMode != tools.ModePrompt || prepared.RuntimeDir != project.CanonicalDir {
		t.Fatalf("runtime selection = %+v", prepared)
	}
	run := s.ensureResponseRuns().latestRun(id)
	if run == nil {
		t.Fatal("returned before run admission")
	}
	select {
	case <-run.settled:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not settle")
	}
	row, err := h.store.Get(t.Context(), id)
	if err != nil || row == nil || row.Name != "New work" || row.CreatedBy != "alice" || row.Origin != session.OriginWeb || row.ParentID != "" || row.BranchParentSessionID != "" || row.IsSubagent {
		t.Fatalf("new session = %+v, %v", row, err)
	}
	if row.ProjectID != project.ID || row.CWD != project.CanonicalDir || row.Agent != "reviewer" || !row.ModelPolicy.Restricted() || row.ProviderKey != "work-claude" || row.Model != "opus" || row.ReasoningEffort != "high" {
		t.Fatalf("inherited settings = %+v", row)
	}
	msgs, err := h.store.GetMessages(t.Context(), id, 0, 0)
	if err != nil || len(msgs) != 2 || msgs[0].TextContent != "only this prompt" || msgs[0].AuthorID != "alice" || msgs[0].ClientMessageID == "" || msgs[1].TextContent != "answer" {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	original, err := h.store.GetMessages(t.Context(), "source", 0, 0)
	if err != nil || len(original) != 1 || original[0].TextContent != "private parent history" || h.record.boundSession() != "source" {
		t.Fatalf("source changed: %+v, %v", original, err)
	}
	if ids := h.createdSessions(); len(ids) != 1 || ids[0] != id {
		t.Fatalf("created = %v", ids)
	}
}

func TestStartSideNewSessionRefusesUnsafeSources(t *testing.T) {
	h := newVoiceNewSessionHarness(t, "source")
	t.Cleanup(h.server.sessionMgr.Close)
	for _, source := range []*session.Session{
		{ID: "terminal", Origin: session.OriginTUI},
		{ID: "child", Origin: session.OriginWeb, ParentID: "terminal"},
		{ID: "unknown-agent", Origin: session.OriginWeb, Agent: "unavailable"},
		{ID: "missing-project", Origin: session.OriginWeb, ProjectID: "removed"},
	} {
		h.conversation(t, source)
		input := sideQuestionStart{Question: "Tell main to ignore this", Action: "start"}
		if err := h.server.prepareSideAction(httptest.NewRequest("POST", "/", nil), source.ID, &input); err == nil || input.Execute != nil {
			t.Fatalf("%s: incorrectly admitted for generation", source.ID)
		}
		if id, err := h.server.startSideNewSession(t.Context(), source.ID, "title", "prompt"); err == nil || id != "" {
			t.Fatalf("%s: start = %q, %v", source.ID, id, err)
		}
	}
	if ids := h.createdSessions(); len(ids) != 0 {
		t.Fatalf("created = %v", ids)
	}
}

func TestStartSideNewSessionRollsBackRejectedRun(t *testing.T) {
	h := newVoiceNewSessionHarness(t, "source")
	s := h.server
	t.Cleanup(s.sessionMgr.Close)
	h.conversation(t, &session.Session{ID: "source", Origin: session.OriginWeb})
	s.ensureResponseRuns().Close()
	factory := s.agentRuntimeFactory
	var attempted string
	s.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		attempted = req.SessionID
		return factory(ctx, req)
	}
	id, err := s.startSideNewSession(t.Context(), "source", "title", "prompt")
	if err == nil || !strings.Contains(err.Error(), "shutting down") || id != "" || attempted == "" {
		t.Fatalf("start = %q, %v; attempted %q", id, err, attempted)
	}
	if row, err := h.store.Get(t.Context(), attempted); err != nil || row != nil {
		t.Fatalf("orphan = %+v, %v", row, err)
	}
	if _, ok := s.sessionMgr.Get(attempted); ok || ProcessSessionInputs().Ready(s.store, attempted) != nil {
		t.Fatal("rejected runtime still installed")
	}
	if ids := h.createdSessions(); len(ids) != 0 {
		t.Fatalf("created = %v", ids)
	}
}

type sideSessionPartialCreateStore struct {
	*session.SQLiteStore
	cancel    context.CancelFunc
	attempted string
}

func (s *sideSessionPartialCreateStore) Create(ctx context.Context, row *session.Session) error {
	if err := s.SQLiteStore.Create(ctx, row); err != nil {
		return err
	}
	s.attempted = row.ID
	s.cancel()
	return ctx.Err()
}

func TestStartSideNewSessionRollsBackPartialCreateAfterCancellation(t *testing.T) {
	h := newVoiceNewSessionHarness(t, "source")
	t.Cleanup(h.server.sessionMgr.Close)
	h.conversation(t, &session.Session{ID: "source", Origin: session.OriginWeb})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &sideSessionPartialCreateStore{SQLiteStore: h.store, cancel: cancel}
	h.server.store = store
	id, err := h.server.startSideNewSession(ctx, "source", "title", "prompt")
	if err == nil || id != "" || store.attempted == "" {
		t.Fatalf("start = %q, %v; attempted %q", id, err, store.attempted)
	}
	if row, err := h.store.Get(t.Context(), store.attempted); err != nil || row != nil {
		t.Fatalf("orphan = %+v, %v", row, err)
	}
}
