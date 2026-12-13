package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

func saveAgentRefreshFixture(t *testing.T, srv *serveServer, op string, files map[string]map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"op": op, "name": "ada", "files": files})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/chat/admin/agents/files", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	srv.httpHandler().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("%s agent files: status=%d body=%s", op, res.Code, res.Body.String())
	}
}

func TestWebAgentCreateAndEditReachesNextProviderTurn(t *testing.T) {
	coord := NewSessionInputCoordinator()
	t.Cleanup(SwapProcessSessionInputs(coord))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "default-model"}}}
	var providers []*serveRuntimePersistentProvider
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		provider := &serveRuntimePersistentProvider{}
		runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store, Inputs: request.Inputs, RestoreSettings: request.settings, RestoreAgentSkills: request.agentSkills}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID: request.SessionID, Platform: runpkg.PlatformWeb, Cwd: request.RuntimeDir, AgentName: request.Agent,
			DeferSession: true, Provider: request.Provider, Model: request.Model, ProviderInstance: provider,
		}, nil)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
		return env.runtime, nil
	}
	newWebServer := func(pin string, names ...string) *serveServer {
		srv := &serveServer{
			cfg: serveServerConfig{ui: true, basePath: "/chat", agentName: pin}, cfgRef: cfg, store: store,
			agentRuntimeFactory: factory, runtimeFactory: factory,
			sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
				return factory(ctx, serveRuntimeRequest{})
			}),
		}
		srv.installAgentChoices(names)
		t.Cleanup(srv.sessionMgr.Close)
		return srv
	}
	srv := newWebServer("")
	getHTML := func() string {
		res := httptest.NewRecorder()
		srv.httpHandler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/chat/", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("index status=%d body=%s", res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	if got := getHTML(); !strings.Contains(got, `TERM_LLM_AGENT_NAMES=[]`) {
		t.Fatal("initial HTML did not advertise empty choices")
	}
	sub, err := srv.ensureEventBroker().Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.ensureEventBroker().Unsubscribe(sub.ID)
	fixture := func(text string) map[string]any { return map[string]any{"data": []byte(text)} }
	definition := "name: AdaLabel\ndescription: Fixture agent\nmodel: agent-default\ntools:\n  enabled: [read_file]\n"
	saveAgentRefreshFixture(t, srv, "create", map[string]map[string]any{
		"agent.yaml":       fixture(definition),
		"system.md":        fixture("Fixture prompt.\n{{file:prompts/voice.md}}\n"),
		"prompts/voice.md": fixture("FIRST-FIXTURE-VOICE"),
	})
	_, catalog := agentCatalogRequest(t, srv, http.MethodGet)
	if catalog.Selectable == nil || !slices.Equal(*catalog.Selectable, []string{"ada"}) || !catalog.ApprovalActions["ada"] || len(catalog.Agents) != 1 || catalog.Agents[0].Name != "ada" {
		t.Fatalf("live catalog = %#v", catalog)
	}
	if got := getHTML(); !strings.Contains(got, `TERM_LLM_AGENT_NAMES=["ada"]`) || !strings.Contains(got, `TERM_LLM_AGENT_APPROVAL_ACTIONS={"":false,"ada":true}`) {
		t.Fatal("newly loaded HTML still has the old choices or approval metadata")
	}
	select {
	case event := <-sub.Events:
		if event.Type != "agents.changed" || event.SessionID != "" || !serveEventRelevant(event, nil) {
			t.Fatalf("unexpected event: %+v", event)
		}
	default:
		t.Fatal("agent create did not publish a global event")
	}

	id := session.NewID()
	turn := func(body string) string {
		t.Helper()
		status, response := doResponsesFirstParty(t, srv, body, id)
		if status != http.StatusOK {
			t.Fatalf("turn failed: status=%d body=%#v", status, response)
		}
		return response["id"].(string)
	}
	assertProviderPrompt := func(provider *serveRuntimePersistentProvider, want, obsolete string) {
		t.Helper()
		if len(provider.received) != 1 || provider.importCalls != 0 {
			t.Fatalf("expected a fresh provider given one request; requests=%d imports=%d", len(provider.received), provider.importCalls)
		}
		var text strings.Builder
		for _, msg := range provider.received[0] {
			if msg.Role == core.RoleSystem {
				text.WriteString(core.MessageText(msg))
			}
		}
		if got := text.String(); strings.Count(got, want) != 1 || obsolete != "" && strings.Contains(got, obsolete) {
			t.Fatalf("system prompt = %q, want %q exactly once and no %q", got, want, obsolete)
		}
	}
	firstID := turn(`{"input":"first","client_message_id":"first","agent":"ada","provider":"mock","model":"selected-model"}`)
	assertProviderPrompt(providers[0], "FIRST-FIXTURE-VOICE", "")

	// A save during activity does not cancel or evict the existing runtime.
	first, _ := srv.sessionMgr.Get(id)
	first.setActiveInterrupt(&runtimeInterruptState{})
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"prompts/voice.md": fixture("SECOND-FIXTURE-VOICE"),
	})
	stillActive, _ := srv.sessionMgr.Get(id)
	if stillActive != first || !first.hasActiveRun() {
		t.Fatal("save interrupted the installed runtime")
	}
	first.setActiveInterrupt(nil)
	secondID := turn(fmt.Sprintf(`{"input":"second","client_message_id":"second","previous_response_id":%q}`, firstID))
	assertProviderPrompt(providers[1], "SECOND-FIXTURE-VOICE", "FIRST-FIXTURE-VOICE")

	// Unrelated files may be read by hooks or custom tools. Even if the rendered
	// prompt and tool names match, a different runtime must handle the next turn.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"assets/opaque.txt": fixture("opaque asset"),
		"agent.yaml":        fixture(strings.Replace(definition, "agent-default", "changed-default", 1)),
	})
	turn(fmt.Sprintf(`{"input":"third","client_message_id":"third","previous_response_id":%q}`, secondID))
	assertProviderPrompt(providers[2], "SECOND-FIXTURE-VOICE", "FIRST-FIXTURE-VOICE")
	persisted, err := store.Get(ctx, id)
	if err != nil || persisted.Agent != "ada" || persisted.Model != "selected-model" {
		t.Fatalf("session lost its selection: %+v, %v", persisted, err)
	}

	// Seed a real compaction boundary. ApplyCompaction drops the leading
	// SystemText from the compacted tail, so the refreshed runtime must supply
	// the new fragment exactly once without appending a stale system row.
	if _, _, _, err := session.ApplyCompaction(ctx, store, persisted, nil, &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("SECOND-FIXTURE-VOICE"), core.UserText("compacted context"), core.AssistantText("summary")},
	}); err != nil {
		t.Fatal(err)
	}

	// On restart there is no generation cache. Durable prompt refresh must
	// still detect the replacement and avoid resuming the old provider state.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"prompts/voice.md": fixture("RESTART-FIXTURE-VOICE"),
	})
	srv.sessionMgr.Close()
	restore := SwapProcessSessionInputs(NewSessionInputCoordinator())
	defer restore()
	srv = newWebServer("ada")
	// Use the durable message cursor that native Recent obtains after restart.
	latest := srv.latestDurableResponseIDForSession(ctx, id)
	if latest == "" {
		t.Fatal("no durable response cursor after restart")
	}
	_, pinnedCatalog := agentCatalogRequest(t, srv, http.MethodGet)
	if pinnedCatalog.Selectable == nil || len(*pinnedCatalog.Selectable) != 0 || len(pinnedCatalog.Agents) != 1 {
		t.Fatalf("pinned catalog = %#v, want summary without selectable agents", pinnedCatalog)
	}
	restarted := turn(fmt.Sprintf(`{"input":"after restart","client_message_id":"restart","previous_response_id":%q}`, latest))
	assertProviderPrompt(providers[3], "RESTART-FIXTURE-VOICE", "SECOND-FIXTURE-VOICE")
	// A pin changes selection, not the lifetime of its definition.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{"prompts/voice.md": fixture("PINNED-FIXTURE-VOICE")})
	turn(fmt.Sprintf(`{"input":"pinned follow-up","client_message_id":"pinned","previous_response_id":%q}`, restarted))
	assertProviderPrompt(providers[4], "PINNED-FIXTURE-VOICE", "RESTART-FIXTURE-VOICE")
}
