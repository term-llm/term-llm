package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func restartFixture(t *testing.T, p *Provider) core.Request {
	t.Helper()
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, user("second"))
	return req
}
func TestReviewResumeErrorsPreserveState(t *testing.T) {
	for _, method := range []string{"session/list", "session/resume", "session/load"} {
		t.Run(method, func(t *testing.T) {
			p := fixtureProvider(t)
			req := restartFixture(t, p)
			id := p.state.SessionID
			scripts := map[string]any{method: []any{map[string]any{"error": map[string]any{"code": -32000, "message": "AUTHENTICATION REQUIRED"}}}}
			if method == "session/load" {
				scripts["session/resume"] = []any{map[string]any{"error": map[string]any{"code": -32601, "message": "unsupported"}}}
			}
			scripted(t, scripts)
			_, err := drain(t, p, req, "")
			if err == nil || !strings.Contains(err.Error(), "agy-login") {
				t.Fatalf("%v", err)
			}
			if p.state.SessionID != id || p.state.MessagesSent != 2 {
				t.Fatal("transient/auth error reset native cursor")
			}
			if strings.Count(logText(t), `"method":"session/new"`) != 1 {
				t.Fatal("auth error silently started a new session")
			}
		})
	}
	p := fixtureProvider(t)
	req := restartFixture(t, p)
	id := p.state.SessionID
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.ensureProcess(ctx, req, systemAppend(req)); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if p.state.SessionID != id {
		t.Fatal("cancellation reset cursor")
	}
}
func TestReviewListPaginationAndMissingSession(t *testing.T) {
	p := fixtureProvider(t)
	req := restartFixture(t, p)
	scripted(t, map[string]any{"session/list": []any{map[string]any{"result": map[string]any{"sessions": []any{}, "nextCursor": "second"}}, map[string]any{"result": map[string]any{"sessions": []any{}}}}})
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	text := logText(t)
	if strings.Count(text, `"method":"session/list"`) != 2 || strings.Count(text, `"method":"session/new"`) != 2 {
		t.Fatal(text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, `"method":"session/list"`) && strings.Contains(line, `"cursor":""`) {
			t.Fatal("empty cursor sent")
		}
	}
}
func TestReviewListCapabilityAndLoadReplaySuppression(t *testing.T) {
	p := fixtureProvider(t)
	req := restartFixture(t, p)
	scripted(t, map[string]any{"session/resume": []any{map[string]any{"error": map[string]any{"code": -32601, "message": "unavailable"}}}})
	events, err := drain(t, p, req, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logText(t), `"method":"session/load"`) {
		t.Fatal("load fallback missing")
	}
	for _, event := range events {
		if strings.Contains(event.Text, "MUST NOT REPLAY") {
			t.Fatal("load replay leaked")
		}
	}
	proc := &process{}
	if _, err := p.sessionExists(context.Background(), proc, "missing"); err == nil {
		t.Fatal("list invoked without advertised capability")
	}
}
func TestReviewForeignAndMissingImportedDirectoriesReplay(t *testing.T) {
	for _, outside := range []bool{true, false} {
		t.Run(map[bool]string{true: "outside", false: "missing"}[outside], func(t *testing.T) {
			p := fixtureProvider(t)
			req := restartFixture(t, p)
			state := p.state
			if outside {
				state.SessionDir = filepath.Join(t.TempDir(), "foreign")
			} else {
				if err := os.RemoveAll(state.SessionDir); err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(state)
			if err := p.ImportProviderState(raw); err != nil {
				t.Fatal(err)
			}
			if p.state.SessionID != "" {
				t.Fatal("foreign cursor retained")
			}
			if _, err := drain(t, p, req, ""); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestReviewTurnContextDoesNotRestartProcess(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	stable := append([]core.Message(nil), req.Messages...)
	dev := core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "ephemeral roster one"}}}
	req.ProviderConversation = &core.ProviderConversation{Messages: stable, TurnContext: []core.Message{dev}}
	req.Messages = core.WithTurnContext(stable, []core.Message{dev})
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	proc := p.process
	stable = append(stable, user("second"))
	dev.Parts = []core.Part{{Type: core.PartText, Text: "ephemeral roster two"}}
	req.ProviderConversation = &core.ProviderConversation{Messages: stable, TurnContext: []core.Message{dev}}
	req.Messages = core.WithTurnContext(stable, []core.Message{dev})
	if strings.Contains(systemAppend(req), "ephemeral roster") {
		t.Fatal("turn context in append")
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if p.process != proc {
		t.Fatal("turn context forced process restart")
	}
	for _, line := range strings.Split(logText(t), "\n") {
		if strings.Contains(line, `"method":"session/prompt"`) && strings.Contains(line, "roster two") {
			return
		}
	}
	t.Fatal("turn context was not delivered in prompt")
}
func TestReviewConfigOptionsSkipUnchangedAndUseSuffixedRoster(t *testing.T) {
	p := fixtureProvider(t)
	req := request("hello")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logText(t), `"method":"session/set_config_option"`) {
		t.Fatal("redundant configuration calls")
	}
	p.process.options = map[string]configOption{"model": {ID: "model", Current: "gemini-4-neon-low", Options: []configChoice{{Value: "gemini-4-neon-high"}, {Value: "gemini-4-neon-low"}}}}
	if err := p.configure(context.Background(), p.process, "gemini-4-neon-high", ""); err != nil {
		t.Fatal(err)
	}
	text := logText(t)
	if !strings.Contains(text, `"value":"gemini-4-neon-high"`) || strings.Contains(text, `"configId":"thought_level"`) {
		t.Fatal(text)
	}
}
func TestReviewForkCapabilityAndLockFailureOwnership(t *testing.T) {
	for _, raw := range []string{"null", "false", " false "} {
		if (acp.SessionCapabilities{Fork: json.RawMessage(raw)}).SupportsFork() {
			t.Fatal(raw)
		}
	}
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.SessionID = "branch"
	req.Messages = append(req.Messages, user("fork"))
	// Fork opens the conversation. A fallible native lock must retain its id.
	if err := privateDir(filepath.Join(p.root, "locks")); err != nil {
		t.Fatal(err)
	}
	release, err := filelock.TryLock(filepath.Join(p.root, "locks", "fork-session.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := drain(t, p, req, ""); err == nil {
		t.Fatal("expected native lock failure")
	}
	if p.state.SessionID != "fork-session" || p.state.ForkFrom != "" {
		t.Fatalf("fork orphaned: %+v", p.state)
	}
	data, err := os.ReadFile(filepath.Join(p.state.SessionDir, "term-llm-state.json"))
	if err != nil || !strings.Contains(string(data), "fork-session") {
		t.Fatal("fork ownership not persisted")
	}
}
func TestReviewChildExitImmediatelyReleasesResources(t *testing.T) {
	p := fixtureProvider(t)
	req := request("hello")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	proc := p.process
	id := p.state.SessionID
	if err := proc.owned.Close(); err != nil {
		t.Fatal(err)
	}
	<-proc.done
	processes.mu.Lock()
	present := processes.entries[proc]
	processes.mu.Unlock()
	if present {
		t.Fatal("exited process retained pool slot")
	}
	release, err := filelock.TryLock(filepath.Join(p.root, "locks", id+".lock"))
	if err != nil {
		t.Fatal("native lock leaked")
	}
	_ = release()
}
func TestReviewIdleTimerGenerationIgnoresStaleCallback(t *testing.T) {
	clock := &manualClock{now: time.Unix(100, 0)}
	pool := processPool{entries: map[*process]bool{}}
	proc := &process{clock: clock, done: make(chan struct{})}
	pool.entries[proc] = true
	pool.idle(proc)
	stale := clock.timers[0]
	if !pool.activate(proc) {
		t.Fatal("activation failed")
	}
	pool.idle(proc)
	stale.fn()
	if !pool.entries[proc] {
		t.Fatal("stale timer killed a newer idle generation")
	}
}
func TestReviewCatalogIgnoresHeadersAndUsesSeparateCache(t *testing.T) {
	p := fixtureProvider(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	models := parseModels("Available models\nmodel\tname\ngemini-4-neon-high\tGemini 4 Neon (High)\nnoise not a model\n")
	if len(models) != 1 || models[0].ID != "gemini-4-neon" {
		t.Fatalf("%+v", models)
	}
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ReadModelCache("agy-bin"); err == nil {
		t.Fatal("legacy cache was written")
	}
	if len(CachedModels()) != 1 {
		t.Fatal("safe catalog missing")
	}
}
func TestReviewIdentityAndLegacyHint(t *testing.T) {
	p := fixtureProvider(t)
	p.model = ""
	if strings.Contains(p.Name(), ", )") {
		t.Fatal(p.Name())
	}
	version := buildinfo.Version
	buildinfo.Version = "test-build-123"
	defer func() { buildinfo.Version = version }()
	if _, err := drain(t, p, request("hello"), ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logText(t), "test-build-123") {
		t.Fatal("ClientInfo version is not build identity")
	}
	if (&Provider{}).processError(&acp.RPCError{Code: -32000, Message: "AUTHENTICATION REQUIRED"}).Error() == "" {
		t.Fatal("missing guidance")
	}
}

func TestReviewEphemeralLaneWorksWhenAllMainSlotsAreBusy(t *testing.T) {
	p := fixtureProvider(t)
	var placeholders []*process
	processes.mu.Lock()
	for i := 0; i < processLimit; i++ {
		proc := &process{busy: true}
		processes.entries[proc] = true
		placeholders = append(placeholders, proc)
	}
	processes.mu.Unlock()
	defer func() {
		processes.mu.Lock()
		for _, proc := range placeholders {
			delete(processes.entries, proc)
		}
		processes.mu.Unlock()
	}()
	req := request("title")
	req.Ephemeral = true
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("title blocked by main process cap: %v", err)
	}
	if len(ephemeralSlots) != 0 {
		t.Fatal("ephemeral lane leaked")
	}
}
func TestReviewConfigureCrashReleasesSlotAndLock(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	req.Model = "gemini-4-neon-low"
	scripted(t, map[string]any{"session/set_config_option": []any{map[string]any{"exit": true}}})
	if _, err := drain(t, p, req, ""); err == nil {
		t.Fatal("expected configure child crash")
	}
	proc := p.process
	if proc == nil {
		t.Fatal("missing crash process handle")
	}
	<-proc.done
	processes.mu.Lock()
	present := processes.entries[proc]
	processes.mu.Unlock()
	if present {
		t.Fatal("configure crash retained slot")
	}
	release, err := filelock.TryLock(filepath.Join(p.root, "locks", p.state.SessionID+".lock"))
	if err != nil {
		t.Fatal("configure crash retained lock")
	}
	_ = release()
}
func TestReviewPurgeHintOnlyOnceAndWhenCacheExists(t *testing.T) {
	p := fixtureProvider(t)
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	req := request("first")
	events, err := drain(t, p, req, "")
	if err != nil {
		t.Fatal(err)
	}
	hints := func(events []core.Event) int {
		n := 0
		for _, event := range events {
			if strings.Contains(event.Text, "purge-legacy-copies") {
				n++
			}
		}
		return n
	}
	if hints(events) != 0 {
		t.Fatal("hint without legacy cache")
	}
	if err := os.MkdirAll(filepath.Join(cacheDir, "term-llm", "agy-bin"), 0700); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, user("second"))
	events, err = drain(t, p, req, "")
	if err != nil || hints(events) != 1 {
		t.Fatalf("first hint: %d %v", hints(events), err)
	}
	p.ResetConversation()
	events, err = drain(t, p, req, "")
	if err != nil || hints(events) != 0 {
		t.Fatalf("repeated hint: %d %v", hints(events), err)
	}
}

func TestReviewUnsupportedForkReplaysWithoutCallingFork(t *testing.T) {
	p := fixtureProvider(t)
	var init map[string]any
	if err := json.Unmarshal(initializeFixture, &init); err != nil {
		t.Fatal(err)
	}
	init["agentCapabilities"].(map[string]any)["sessionCapabilities"].(map[string]any)["fork"] = false
	scripted(t, map[string]any{"initialize": []any{map[string]any{"result": init}, map[string]any{"result": init}}})
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.SessionID = "unsupported-fork-branch"
	req.Messages = append(req.Messages, user("branch"))
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	log := logText(t)
	if strings.Contains(log, `"method":"session/fork"`) || strings.Count(log, `"method":"session/new"`) != 2 {
		t.Fatal(log)
	}
}
