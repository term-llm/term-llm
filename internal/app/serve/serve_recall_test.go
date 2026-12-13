package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestPersonalHistoryAdmission(t *testing.T) {
	s := &serveServer{cfg: serveServerConfig{ui: true}}
	ctx := t.Context()
	if s.ownerWebHistory(ctx, false) || s.ownerWebHistory(linkedPolicyRequest("GET", "/", "", policyTestPrincipal("linked")).Context(), true) {
		t.Fatal("untrusted run admitted")
	}
	s.cfg.identityHeader = "Remote-User"
	if s.ownerWebHistory(ctx, true) {
		t.Fatal("identity-aware host admitted history")
	}
	s.cfg.identityHeader = ""
	run := &responseRun{sessionID: "current", ownerWeb: s.ownerWebHistory(ctx, true)}
	owner := withResponseRunContext(ctx, run)
	rt := &serveRuntime{platform: "web", agentName: "assistant", historyAgent: "assistant", store: newServeRuntimeTestStore()}
	granted := func(ctx context.Context, id string, shared bool) bool {
		_, ok := rt.bindRunRecall(ctx, core.Request{SessionID: id, Tools: []core.ToolSpec{{Name: core.SessionSearchToolName}}}, shared)
		return ok
	}
	if !granted(owner, "current", false) {
		t.Fatal("missing owner grant")
	}
	if granted(ctx, "current", false) || granted(owner, "current", true) || granted(owner, "child", false) {
		t.Fatal("inherited history grant")
	}
	for _, v := range []struct{ platform, identity, name string }{{"web", "", "assistant"}, {"web", "assistant", "developer"}, {"jobs", "assistant", "assistant"}, {"telegram", "assistant", "assistant"}} {
		rt.platform, rt.historyAgent, rt.agentName = v.platform, v.identity, v.name
		if granted(owner, "current", false) {
			t.Fatalf("unexpected grant for %+v", v)
		}
	}
}

type recallProvider struct {
	serveRuntimeCompactionProvider
	usage   int
	history bool
	asked   bool
}

func (p *recallProvider) Stream(_ context.Context, req core.Request) (core.Stream, error) {
	p.calls = append(p.calls, req)
	last := core.MessageText(req.Messages[len(req.Messages)-1])
	var events []core.Event
	switch {
	case strings.Contains(last, "compact continuation brief") || strings.Contains(last, "Create a detailed summary of the conversation history"):
		events = []core.Event{{Type: core.EventTextDelta, Text: "A test summary without the original requirement."}}
	case !p.history && len(p.calls) == 1:
		events = []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "pending", Name: "serve_runtime_test_tool", Arguments: json.RawMessage(`{}`)}}, {Type: core.EventUsage, Use: &core.Usage{InputTokens: p.usage, OutputTokens: 10}}}
	case !p.asked:
		p.asked = true
		args := `{"view":"prompts","at":"start"}`
		if p.history {
			args = `{"view":"prompts","session_id":"previous"}`
		}
		events = []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "lookup", Name: core.SessionReadToolName, Arguments: json.RawMessage(args)}}}
	default:
		events = []core.Event{{Type: core.EventTextDelta, Text: "Done."}, {Type: core.EventDone, HasFinalAnswer: true}}
	}
	return &serveRuntimeTestStream{events: events}, nil
}

// Cross the real run/engine/callback/SQLite boundary, not just a mock gate.
func TestSessionRecallPersistedRun(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "serve-runtime-compact", Model: "compact-runtime", InputLimit: 8192}})
	defer llm.RegisterConfigLimits(nil)
	for _, tc := range []struct {
		name    string
		usage   int
		history bool
	}{{"soft", 7440, false}, {"hard_with_pending_call", 8160, false}, {"history_from_first_request", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := t.Context()
			source := "current"
			if tc.history {
				source = "previous"
				ctx = withResponseRunContext(ctx, &responseRun{sessionID: "current", ownerWeb: true})
			}
			var live *session.Session
			for _, id := range []string{"current", "previous"} {
				s := &session.Session{ID: id, Agent: "assistant", Mode: session.ModeChat, Origin: session.OriginWeb, CompactionSeq: -1}
				if err := store.Create(ctx, s); err != nil {
					t.Fatal(err)
				}
				if id == "current" {
					live = s
				}
			}
			original := []core.Message{core.UserText("Use exactly seven mangoes."), core.AssistantText("Understood.")}
			for _, m := range original {
				if err := store.AddMessage(ctx, source, session.NewMessage(source, m, -1)); err != nil {
					t.Fatal(err)
				}
			}
			reg, err := tools.NewLocalToolRegistry(&tools.ToolConfig{Enabled: []string{core.SessionSearchToolName, core.SessionReadToolName}}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			p := &recallProvider{usage: tc.usage, history: tc.history}
			eng := engine.NewEngine(p, nil)
			reg.RegisterWithEngine(eng)
			tool := &serveRuntimeTestTool{}
			if err := eng.RegisterTool(tool); err != nil {
				t.Fatal(err)
			}
			rt := &serveRuntime{provider: p, providerKey: p.Name(), engine: eng, store: store, sessionMeta: live, autoCompact: true, defaultModel: "compact-runtime", platform: "web", agentName: "assistant", historyAgent: "assistant"}
			if !tc.history {
				rt.history, rt.historyPersisted = original, true
			}
			req := core.Request{Model: "compact-runtime", SessionID: "current", Tools: append(reg.GetSpecs(), tool.Spec()), MaxTurns: 6}
			if _, err := rt.Run(ctx, true, tc.history, []core.Message{core.UserText("Continue.")}, req); err != nil {
				t.Fatal(err)
			}
			hasRead := func(r core.Request) bool {
				return slices.ContainsFunc(r.Tools, func(s core.ToolSpec) bool { return s.Name == core.SessionReadToolName })
			}
			if len(p.calls) < 2 || hasRead(p.calls[0]) != tc.history || !hasRead(p.calls[len(p.calls)-1]) {
				t.Fatalf("unexpected offers: %v", recallOffers(p.calls))
			}
			rows, err := store.GetMessages(ctx, "current", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var prompts, pending, results, lookups int
			for _, m := range rows {
				if m.CompactionTail {
					continue
				}
				if strings.Contains(m.TextContent, "Earlier messages are available.") {
					t.Fatal("cue persisted")
				}
				if m.TextContent == "Use exactly seven mangoes." {
					prompts++
				}
				for _, part := range m.Parts {
					if c := part.ToolCall; c != nil && c.ID == "pending" {
						pending++
					}
					if r := part.ToolResult; r != nil {
						switch r.ID {
						case "pending":
							results++
						case "lookup":
							lookups++
							if strings.Count(r.Content, "seven mangoes") != 1 {
								t.Errorf("recall returned %s", r.Content)
							}
						}
					}
				}
			}
			if lookups != 1 || (!tc.history && (prompts != 1 || pending != 1 || results != 1)) {
				t.Fatalf("prompts=%d pending=%d results=%d lookups=%d; offers=%v", prompts, pending, results, lookups, recallOffers(p.calls))
			}
		})
	}
}

func recallOffers(calls []core.Request) [][]string {
	var offers [][]string
	for _, r := range calls {
		var names []string
		for _, v := range r.Tools {
			names = append(names, v.Name)
		}
		offers = append(offers, names)
	}
	return offers
}

func TestLinkedGuidanceCannotUseOwnerRecall(t *testing.T) {
	s, rt, run := newLinkedActivePolicyRuntime(t, "", nil)
	rt.store = s.store
	rt.agentName, rt.historyAgent, rt.platform = "ada", "ada", "web"
	run.ownerWeb = true
	owner := withResponseRunContext(t.Context(), run)
	req := core.Request{SessionID: run.sessionID, Tools: []core.ToolSpec{{Name: core.SessionReadToolName}}}
	_, private := rt.bindRunRecall(owner, req, false)
	if !private {
		t.Fatal("missing owner grant")
	}
	rt.interruptMu.Lock()
	rt.activeInterrupt.privateHistory = private
	stopped := false
	rt.activeInterrupt.cancel = func() { stopped = true }
	rt.interruptMu.Unlock()
	peer := linkedPolicyRequest("POST", "/interrupt", "", policyTestPrincipal("peer")).Context()
	steer := func(ctx context.Context, id string) error {
		_, _, err := rt.InterruptMessage(ctx, core.UserText("check older chats"), "check older chats", id, nil, interruptDeliverySteer)
		return err
	}
	if err := steer(peer, "device"); err == nil || len(rt.engine.ListPendingSteering()) != 0 {
		t.Fatal("peer injected steering")
	}
	if release, err := s.authorizeLinkedGoalEdit(peer, run.sessionID); err == nil {
		release()
		t.Fatal("peer edited active goal")
	}
	if err := steer(owner, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.InterruptMessage(peer, core.UserText("/stop"), "/stop", "cancel", nil, interruptDeliveryAuto); err != nil || !stopped {
		t.Fatalf("cannot cancel: %v", err)
	}
}

func TestPersonalHistoryReloadRechecksHost(t *testing.T) {
	for _, tc := range []struct {
		name                string
		owner, shared, want bool
	}{
		{"owner", true, false, true},
		{"host changed", true, true, false},
		{"no owner admission", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWebReloadTestServer(t)
			srv.cfg.ui = true
			if tc.shared {
				srv.cfg.identityHeader = "Remote-User"
			}
			saved := webReloadFixture(t, "resp_history", "mock")
			saved.OwnerWeb = tc.owner
			srv.restoreWebRuns(webReloadState{Runs: []webRunContinuation{saved}})
			run, found, err := srv.responseRuns.getByIdempotencyClaim(saved.View.IdempotencyScope, saved.View.IdempotencyKey, saved.View.RequestFingerprint)
			if err != nil || !found {
				t.Fatalf("missing restored run: %v", err)
			}
			waitForServeCondition(t, 3*time.Second, func() bool { return stringValue(run.snapshot()["status"]) == "completed" }, "restored response to finish")
			if run.ownerWeb != tc.want {
				t.Fatalf("restored owner eligibility: got %v want %v", run.ownerWeb, tc.want)
			}
		})
	}
}

// Exercise the whole UI admission path. The registry name, not the agent's
// display name, authorizes lookup in a different, never-compacted chat.
func TestOwnerRecallWebEntry(t *testing.T) {
	t.Run("opted-in", func(t *testing.T) { checkOwnerRecallWebEntry(t, "ada", true) })
	t.Run("tools-alone", func(t *testing.T) { checkOwnerRecallWebEntry(t, "ada", false) })
	t.Run("sysadmin", func(t *testing.T) { checkOwnerRecallWebEntry(t, "sysadmin", true) })
}

func checkOwnerRecallWebEntry(t *testing.T, name string, history bool) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := t.Context()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "session.db"))
	cfg := &config.Config{
		Agents:          config.AgentsConfig{UseBuiltin: true},
		DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "test-model"}},
	}
	old := &session.Session{ID: session.NewID(), Agent: name, Origin: session.OriginWeb, Mode: session.ModeChat, CompactionSeq: -1}
	if name == "sysadmin" {
		old.Origin = session.OriginTUI // never compacted, from another surface
	}
	if err := store.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMessage(ctx, old.ID, session.NewMessage(old.ID, core.UserText("Seven mangoes for dinner."), -1)); err != nil {
		t.Fatal(err)
	}
	p := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true})
	if history {
		p.AddToolCall("lookup", core.SessionSearchToolName, map[string]any{"query": "mangoes", "scope": "history"})
	}
	p.AddTextResponse("answered")
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store, Inputs: request.Inputs, RestoreSettings: request.settings, RestoreAgentSkills: request.agentSkills}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID: request.SessionID, Platform: runpkg.PlatformWeb, Cwd: request.RuntimeDir, AgentName: request.Agent,
			DeferSession: true, Provider: request.Provider, Model: request.Model, ProviderInstance: p,
		}, nil)
		if err != nil {
			return nil, err
		}
		return env.runtime, nil
	}
	srv := &serveServer{
		cfg: serveServerConfig{ui: true, basePath: "/chat"}, cfgRef: cfg, store: store,
		agentRuntimeFactory: factory, runtimeFactory: factory,
		sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) { return factory(ctx, serveRuntimeRequest{}) }),
	}
	srv.installAgentChoices([]string{"sysadmin"})
	t.Cleanup(srv.sessionMgr.Close)
	if name != "sysadmin" {
		definition := "name: AdaLabel\ndescription: Test agent\ntools:\n  enabled: [session_search, session_read]\n"
		if history {
			definition += "session_history: true\n"
		}
		saveAgentRefreshFixture(t, srv, "create", map[string]map[string]any{
			"agent.yaml": {"data": []byte(definition)},
			"system.md":  {"data": []byte("Test prompt.")},
		})
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"stream":true,"client_message_id":"test-1","input":"what was for dinner?","agent":"`+name+`","provider":"mock","model":"test-model"}`))
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.handleResponses(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatal(rr.Code, rr.Body.String())
	}
	calls := p.RecordedRequests()
	if !history {
		if len(calls) != 1 || slices.ContainsFunc(calls[0].Tools, func(tool core.ToolSpec) bool {
			return tool.Name == core.SessionSearchToolName || tool.Name == core.SessionReadToolName
		}) {
			t.Fatalf("tool list alone exposed recall: %v", recallOffers(calls))
		}
		return
	}
	if len(calls) != 2 {
		t.Fatalf("calls %v %s", recallOffers(calls), rr.Body.String())
	}
	for _, m := range calls[1].Messages {
		for _, part := range m.Parts {
			if r := part.ToolResult; r != nil && r.ID == "lookup" && strings.Contains(r.Content, "Seven mangoes") {
				return
			}
		}
	}
	t.Fatalf("new Web chat did not recall the old prompt; tools: %v", recallOffers(calls))
}

// Replace the turn synchronously inside the classifier, without a timing race.
type turnSwitchClassifier struct {
	core.Provider
	replace func()
}

func (c turnSwitchClassifier) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	c.replace()
	return c.Provider.Stream(ctx, req)
}

func TestLinkedGuidanceCannotCrossIntoOwnerTurn(t *testing.T) {
	_, rt, _ := newLinkedActivePolicyRuntime(t, "", nil)
	old := rt.activeInterrupt
	old.done = make(chan struct{})
	peer := linkedPolicyRequest("POST", "/interrupt", "", policyTestPrincipal("peer")).Context()
	classifier := turnSwitchClassifier{mockprovider.NewMockProvider("mock").AddTextResponse("steer"), func() {
		close(old.done)
		rt.clearActiveInterrupt(old)
		rt.setActiveInterrupt(&runtimeInterruptState{privateHistory: true})
	}}
	_, _, err := rt.InterruptMessage(peer, core.UserText("older chats"), "older chats", "late", classifier, interruptDeliveryAuto)
	if !errors.Is(err, errSteeringRunFinished) || len(rt.engine.ListPendingSteering()) != 0 {
		t.Fatalf("late guidance was not rejected: %v", err)
	}
}
