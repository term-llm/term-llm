package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

const testIdlePolicy = `{"idle_hours":5,"retain_turns":2,"retain_tokens":120}`

type idleTestProvider struct {
	*mockprovider.MockProvider
	continuing bool
	owned      bool
	resets     int
	imports    int
	onStream   func(core.Request, bool)
	streamErr  error
}

func (p *idleTestProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ManagesOwnContext: p.owned}
}
func (p *idleTestProvider) ResetConversation() { p.continuing = false; p.resets++ }
func (p *idleTestProvider) ImportProviderState([]byte) error {
	p.continuing = true
	p.imports++
	return nil
}
func (p *idleTestProvider) ExportProviderState() ([]byte, bool) {
	return []byte(`{"has_continuation":true}`), p.continuing
}
func (p *idleTestProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if p.onStream != nil {
		p.onStream(req, p.continuing)
	}
	p.continuing = true
	if p.streamErr != nil {
		return nil, p.streamErr
	}
	return p.MockProvider.Stream(ctx, req)
}

func newIdleTestServer(t *testing.T, store session.Store, p *idleTestProvider) *serveServer {
	t.Helper()
	s := &serveServer{
		cfg: serveServerConfig{ui: true}, store: store, shutdownCh: make(chan struct{}),
		cfgRef: &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "test-model"}}},
	}
	factory := func(_ context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		rt := &serveRuntime{store: store, engine: engine.NewEngine(p, nil), provider: p, providerKey: "mock", defaultModel: "test-model", systemPrompt: "Fresh instructions", platform: "web"}
		rt.inputs.Store(req.Inputs)
		return rt, nil
	}
	s.runtimeFactory = factory
	s.sessionMgr = newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) { return factory(ctx, serveRuntimeRequest{}) })
	s.responseRuns = newServeResponseRunManager()
	s.responseLifecycleOnce.Do(func() {})
	t.Cleanup(func() { close(s.shutdownCh); s.responseRuns.Close(); s.sessionMgr.Close() })
	return s
}

func sendIdleTestResponse(t *testing.T, s *serveServer, sid, previous, client, user, policy string) (*httptest.ResponseRecorder, *responseRun) {
	t.Helper()
	body := map[string]any{"stream": true, "client_message_id": client, "input": user, "previous_response_id": previous}
	if policy != "" {
		body["context_policy"] = json.RawMessage(policy)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(raw)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Term-LLM-UI-Version", "test")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if sid != "" {
		r.Header.Set("session_id", sid)
	}
	w := httptest.NewRecorder()
	s.handleResponses(w, r)
	if w.Code != http.StatusOK {
		return w, nil
	}
	run, ok := s.responseRuns.get(w.Header().Get("x-response-id"))
	if !ok {
		t.Fatalf("accepted response has no managed run: %s", w.Body)
	}
	select {
	case <-run.settled:
	case <-time.After(5 * time.Second):
		t.Fatal("response did not settle")
	}
	return w, run
}

func completeIdleTestResponse(t *testing.T, s *serveServer, sid, previous, client, user, policy string) *responseRun {
	t.Helper()
	w, run := sendIdleTestResponse(t, s, sid, previous, client, user, policy)
	if run == nil || run.snapshot()["status"] != "completed" {
		t.Fatalf("response did not complete: status %d, body %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "event: response.compaction") {
		t.Fatal("idle marker must arrive via durable transcript reconciliation")
	}
	return run
}

func idleTestSQL(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func ageIdleTestTip(t *testing.T, path, sid string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age).UTC()
	idleTestSQL(t, path, `UPDATE messages SET created_at = ? WHERE session_id = ?`, when, sid)
	idleTestSQL(t, path, `UPDATE session_attention SET terminal_at = ? WHERE session_id = ?`, when.UnixMilli(), sid)
	idleTestSQL(t, path, `UPDATE serve_response_lifecycle SET ended_at = ? WHERE session_id = ?`, when.UnixMilli()-1, sid)
	// Neither updated_at nor read/seen timestamps define model-context idle time.
	idleTestSQL(t, path, `UPDATE sessions SET updated_at = CURRENT_TIMESTAMP WHERE id = ?`, sid)
}

func idleTestPrevious(t *testing.T, store session.Store, sid string) string {
	t.Helper()
	rows, err := store.GetMessages(t.Context(), sid, 0, 0)
	if err != nil || len(rows) == 0 {
		t.Fatalf("read durable previous: %v", err)
	}
	return latestDurableResponseID(rows)
}

func TestIdleContextOwnerSendWarmAndCold(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%v", cold), func(t *testing.T) {
			t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
			store, path := openActiveTestStore(t)
			wrapped := session.NewLoggingStore(store, nil)
			p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("old reply").AddTextResponse("bounded reply").AddTextResponse("recent reply").AddTextResponse("fresh reply")}
			s := newIdleTestServer(t, wrapped, p)
			first := completeIdleTestResponse(t, s, "", "", "initial", strings.Repeat("STALE cold archive ", 4096), "")
			sid := first.sessionID
			completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), "bounded", strings.Repeat("BOUNDED archive ", 4096), "")
			completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), "recent", "recent question", "")
			ageIdleTestTip(t, path, sid, 6*time.Hour)
			before, err := store.Get(t.Context(), sid)
			if err != nil {
				t.Fatal(err)
			}
			archived, err := store.GetMessages(t.Context(), sid, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			oldState, err := store.LoadProviderState(t.Context(), sid, "mock")
			if err != nil || len(oldState) == 0 {
				t.Fatalf("missing prior checkpoint: %q, %v", oldState, err)
			}
			previous := latestDurableResponseID(archived)
			if cold {
				p = &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("fresh reply")}
				s = newIdleTestServer(t, wrapped, p)
			}
			imports, resets, calls := p.imports, p.resets, len(p.RecordedRequests())
			if err := store.UpdateContextEstimate(t.Context(), sid, 20500, 7, 120000); err != nil {
				t.Fatal(err)
			}
			p.onStream = func(req core.Request, continuing bool) {
				if continuing || req.CacheRoutingID == before.CacheRoutingID || req.SessionID != sid {
					t.Errorf("old routing or continuation survived: continuing=%v route=%q session=%q", continuing, req.CacheRoutingID, req.SessionID)
				}
				checkpoint, err := store.LoadProviderState(t.Context(), sid, "mock")
				if err != nil || len(checkpoint) != 0 {
					t.Errorf("old provider state before dispatch = %q, %v", checkpoint, err)
				}
				active, err := store.Get(t.Context(), sid)
				if err != nil || active.LastTotalTokens != 0 || active.LastContextWindow != 0 || active.CompactionCount != 1 {
					t.Errorf("old context estimate/boundary before dispatch: %+v %v", active, err)
				}
			}
			completed := completeIdleTestResponse(t, s, sid, previous, "fresh", "new instruction", testIdlePolicy)
			allCalls := p.RecordedRequests()
			if p.resets != resets+1 || p.imports != imports || len(allCalls) != calls+1 {
				t.Fatalf("provider reset/import/calls: %d/%d/%d, got %d/%d/%d", resets+1, imports, calls+1, p.resets, p.imports, len(allCalls))
			}
			var text []string
			for _, msg := range allCalls[calls].Messages {
				text = append(text, core.MessageText(msg))
			}
			joined := strings.Join(text, "\n")
			if len(text) > 5 || strings.Contains(joined, "STALE cold archive") || strings.Contains(joined, strings.Repeat("BOUNDED archive ", 32)) || !strings.Contains(joined, "recent question") || !strings.Contains(joined, engine.CompactionAckText) || text[len(text)-1] != "new instruction" {
				t.Fatalf("provider did not get only the bounded brief and new input: %q", joined)
			}
			after, err := store.Get(t.Context(), sid)
			if err != nil || after.UserTurns != before.UserTurns+1 || after.CompactionCount != 1 || after.CompactionSeq <= archived[len(archived)-1].Sequence {
				t.Fatalf("durable metadata after send: %+v %v", after, err)
			}
			rows, boundary, err := session.LoadScrollbackWithBoundary(t.Context(), store, after)
			if err != nil || boundary < len(archived) || !slices.EqualFunc(archived, rows[:len(archived)], func(a, b session.Message) bool { return a.ID == b.ID && a.TextContent == b.TextContent }) {
				t.Fatalf("old scrollback changed: boundary=%d, err=%v", boundary, err)
			}
			if !session.IsInternalCompactionSummaryMessage(rows[boundary]) || !rows[boundary+1].CompactionTail || rows[len(rows)-2].ClientMessageID != "fresh" || rows[len(rows)-1].ResponseID != completed.id {
				t.Fatal("expected one native summary and hidden ACK before new user and assistant, with genuine durable response attribution")
			}
			// A stale repeat is rejected by normal admission, never re-admitted.
			w, replay := sendIdleTestResponse(t, s, sid, previous, "fresh", "new instruction", testIdlePolicy)
			if replay != nil || w.Code != http.StatusConflict || len(p.RecordedRequests()) != calls+1 {
				t.Fatalf("duplicate stale send was not refused: status=%d run=%p", w.Code, replay)
			}
		})
	}
}

func TestIdleContextNeverRequotesArchive(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	store, path := openActiveTestStore(t)
	p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("old private answer").AddTextResponse("post-cut answer").AddTextResponse("next answer")}
	s := newIdleTestServer(t, store, p)
	first := completeIdleTestResponse(t, s, "", "", "first", "old private question", "")
	sid := first.sessionID
	ageIdleTestTip(t, path, sid, 6*time.Hour)
	completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), "after-cut", "post-cut question", `{"idle_hours":5,"retain_turns":2,"retain_tokens":0}`)
	if got := idleTestRequestText(p.RecordedRequests()[1]); strings.Contains(got, "old private") || !strings.Contains(got, engine.CompactionAckText) {
		t.Fatalf("zero retention did not reset active history: %s", got)
	}
	ageIdleTestTip(t, path, sid, 7*time.Hour)
	completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), "next-cut", "new question", testIdlePolicy)
	got := idleTestRequestText(p.RecordedRequests()[2])
	if strings.Contains(got, "old private") || !strings.Contains(got, "post-cut question") || !strings.Contains(got, "post-cut answer") || strings.Count(got, engine.SummaryPrefix) != 1 {
		t.Fatalf("second idle cut did not stay inside active context: %s", got)
	}
	meta, err := store.Get(t.Context(), sid)
	if err != nil || meta.CompactionCount != 2 {
		t.Fatalf("want two persisted boundaries, got %+v, %v", meta, err)
	}
}

func TestIdleContextIneligibleSendKeepsHistory(t *testing.T) {
	for _, test := range []struct {
		name, policy string
		age          time.Duration
		state        func(*testing.T, *session.SQLiteStore, string, string)
		owned        bool
	}{
		{name: "not idle", age: 4 * time.Hour, policy: testIdlePolicy},
		{name: "invalid policy", age: 6 * time.Hour, policy: `{"idle_hours":5,"retain_turns":1}`},
		{name: "provider owned", age: 6 * time.Hour, policy: testIdlePolicy, owned: true},
		{name: "pending steering", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, store *session.SQLiteStore, path, sid string) {
			if err := store.SavePendingSteering(t.Context(), session.PendingSteering{ID: "unsent", SessionID: sid, Message: core.UserText("queued guidance")}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "tool call at tip", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `UPDATE messages SET parts = json_insert(parts, '$[#]', json_object('Type','tool_call')) WHERE session_id=? AND sequence=(SELECT MAX(sequence) FROM messages WHERE session_id=?)`, sid, sid)
		}},
		{name: "interrupted response", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `UPDATE session_attention SET outcome='cancelled' WHERE session_id=?`, sid)
		}},
		{name: "newer cancelled empty admission", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `INSERT INTO serve_response_lifecycle (response_id,session_id,run_epoch,state,owner_instance_id,fencing_token,lease_expires_at,started_at,ended_at,updated_at) VALUES ('cancelled-empty',?,1,'cancelled','old',-1,0,1,?,1)`, sid, time.Now().Add(-5*time.Hour).UnixMilli())
		}},
		{name: "archived session", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `UPDATE sessions SET archived=1 WHERE id=?`, sid)
		}},
		{name: "durable branch child", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `INSERT INTO session_branches(child_session_id,parent_session_id,fork_after_sequence) VALUES (?,'fork-source',0)`, sid)
		}},
		{name: "shared session", age: 6 * time.Hour, policy: testIdlePolicy, state: func(t *testing.T, _ *session.SQLiteStore, path, sid string) {
			idleTestSQL(t, path, `UPDATE sessions SET share='{"provider":"share","id":"published"}' WHERE id=?`, sid)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
			store, path := openActiveTestStore(t)
			p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("prior answer").AddTextResponse("continue normally"), owned: test.owned}
			s := newIdleTestServer(t, store, p)
			first := completeIdleTestResponse(t, s, "", "", "first", "prior question", "")
			sid := first.sessionID
			ageIdleTestTip(t, path, sid, test.age)
			if test.state != nil {
				test.state(t, store, path, sid)
			}
			completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), "next", "new question", test.policy)
			calls := p.RecordedRequests()
			if len(calls) != 2 || !strings.Contains(idleTestRequestText(calls[1]), "prior question") || strings.Contains(idleTestRequestText(calls[1]), engine.SummaryPrefix) {
				t.Fatalf("ineligible send didn't keep provider history: %v", len(calls))
			}
			meta, err := store.Get(t.Context(), sid)
			if err != nil || meta.CompactionCount != 0 {
				t.Fatalf("ineligible send changed durable boundary: %+v %v", meta, err)
			}
		})
	}
}

func TestIdleContextFailureKeepsInputAndOldTranscript(t *testing.T) {
	for _, writeFails := range []bool{true, false} {
		t.Run(fmt.Sprintf("write_fails=%v", writeFails), func(t *testing.T) {
			t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
			store, path := openActiveTestStore(t)
			p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("prior answer").AddTextResponse("recovered answer")}
			s := newIdleTestServer(t, store, p)
			first := completeIdleTestResponse(t, s, "", "", "first", "prior question", "")
			sid := first.sessionID
			ageIdleTestTip(t, path, sid, 6*time.Hour)
			prev := idleTestPrevious(t, store, sid)
			before, err := store.Get(t.Context(), sid)
			if err != nil {
				t.Fatal(err)
			}
			if writeFails {
				idleTestSQL(t, path, `CREATE TRIGGER refuse_idle_opening BEFORE INSERT ON messages WHEN NEW.client_message_id='next' BEGIN SELECT RAISE(ABORT,'injected opening failure'); END`)
			} else {
				p.streamErr = errors.New("injected provider failure after the atomic commit")
			}
			w, run := sendIdleTestResponse(t, s, sid, prev, "next", "new question", testIdlePolicy)
			if run == nil || run.snapshot()["status"] != "failed" {
				t.Fatalf("expected failed admitted run: %d %s", w.Code, w.Body)
			}
			after, err := store.Get(t.Context(), sid)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := store.GetMessages(t.Context(), sid, 0, 0)
			if err != nil || !slices.ContainsFunc(rows, func(row session.Message) bool { return row.TextContent == "prior question" }) {
				t.Fatalf("failure lost archive: %v", err)
			}
			opening := slices.IndexFunc(rows, func(row session.Message) bool { return row.ClientMessageID == "next" })
			if writeFails {
				if after.Status != session.StatusError {
					t.Fatalf("opening failure left session status %q, want error", after.Status)
				}
				if after.CompactionCount != 0 || after.CacheRoutingID != before.CacheRoutingID || opening != -1 || len(p.RecordedRequests()) != 1 {
					t.Fatalf("opening failure did not roll back entire cut: count=%d opening=%d", after.CompactionCount, opening)
				}
				idleTestSQL(t, path, `DROP TRIGGER refuse_idle_opening`)
			} else if after.CompactionCount != 1 || opening < 0 || rows[opening].Sequence <= after.CompactionSeq {
				t.Fatalf("provider failure lost committed input or boundary: count=%d opening=%d", after.CompactionCount, opening)
			}
			p.streamErr = nil
			// An opening rollback permits the same input ID to retry. After a
			// model error the input was committed, so use ordinary follow-up.
			client := "next"
			if !writeFails {
				client = "after-error"
			}
			completeIdleTestResponse(t, s, sid, idleTestPrevious(t, store, sid), client, "follow up", testIdlePolicy)
			last, err := store.Get(t.Context(), sid)
			if err != nil || after.CompactionCount != last.CompactionCount {
				t.Fatalf("retry moved the idle boundary: %+v %v", last, err)
			}
		})
	}
}

func idleTestRequestText(req core.Request) string {
	var joined strings.Builder
	for _, msg := range req.Messages {
		joined.WriteString(core.MessageText(msg))
		joined.WriteByte('\n')
	}
	return joined.String()
}

func TestIdleContextPolicyOnlyGenuineOwnerWebAppend(t *testing.T) {
	input := core.UserText("new question")
	input.ClientMessageID = "id"
	for _, test := range []struct {
		name string
		edit func(*serveServer, *http.Request, *resolvedResponsesRequest, *bool)
	}{
		{name: "owner browser"},
		{name: "linked device", edit: func(_ *serveServer, r *http.Request, _ *resolvedResponsesRequest, _ *bool) {
			*r = *r.WithContext(linkedPolicyRequest(http.MethodPost, "/v1/responses", "", policyTestPrincipal("peer")).Context())
		}},
		{name: "identity-aware host", edit: func(s *serveServer, _ *http.Request, _ *resolvedResponsesRequest, _ *bool) {
			s.cfg.identityHeader = "Remote-User"
		}},
		{name: "missing authority", edit: func(s *serveServer, _ *http.Request, _ *resolvedResponsesRequest, _ *bool) {
			s.cfg.requireAuth = true
			s.cfg.token = "secret"
		}},
		{name: "API UI header only", edit: func(_ *serveServer, r *http.Request, _ *resolvedResponsesRequest, _ *bool) {
			r.Header.Del("Sec-Fetch-Site")
		}},
		{name: "cross-origin", edit: func(_ *serveServer, r *http.Request, _ *resolvedResponsesRequest, _ *bool) {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Origin", "https://other.example")
		}},
		{name: "synchronous", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) { rr.req.Stream = false }},
		{name: "stateless", edit: func(_ *serveServer, _ *http.Request, _ *resolvedResponsesRequest, stateful *bool) { *stateful = false }},
		{name: "fresh", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			rr.previousResponseID = ""
		}},
		{name: "recovery", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			rr.req.RecoverUnsent = true
		}},
		{name: "branch", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) { rr.req.Branch = true }},
		{name: "swap", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			rr.req.ModelSwap = &responsesModelSwapRequest{}
		}},
		{name: "multi-user", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			rr.inputMessages = []core.Message{input, input}
		}},
		{name: "tool output", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			rr.inputMessages = []core.Message{{Role: core.RoleTool}}
		}},
		{name: "synthetic goal prompt", edit: func(_ *serveServer, _ *http.Request, rr *resolvedResponsesRequest, _ *bool) {
			goal := input
			goal.Parts = append(slices.Clone(input.Parts), core.Part{Type: core.PartGoalSteering})
			rr.inputMessages = []core.Message{goal}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			r.Header.Set("X-Term-LLM-UI-Version", "test")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			s := &serveServer{cfg: serveServerConfig{ui: true}}
			rr := resolvedResponsesRequest{firstParty: true, previousResponseID: "resp_msg_1", inputMessages: []core.Message{input}, req: responsesCreateRequest{Stream: true, ContextPolicy: json.RawMessage(testIdlePolicy)}}
			stateful := true
			if test.edit != nil {
				test.edit(s, r, &rr, &stateful)
			}
			got := s.responseIdleContextPolicy(r.Context(), r, rr, stateful, nil, nil)
			if (got != nil) != (test.edit == nil) {
				t.Fatalf("admitted policy for %q: %+v", test.name, got)
			}
		})
	}
}

func TestIdleContextRecheckOnlyFallsBackForSafeEligibilityLoss(t *testing.T) {
	for _, reason := range []string{"branch", "pending", "goal", "changed transcript", "lost lease", "SQL error"} {
		t.Run(reason, func(t *testing.T) {
			t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
			store, path := openActiveTestStore(t)
			p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("prior answer").AddTextResponse("next answer")}
			s := newIdleTestServer(t, store, p)
			first := completeIdleTestResponse(t, s, "", "", "first", "prior question", "")
			sid := first.sessionID
			ageIdleTestTip(t, path, sid, 6*time.Hour)
			rt, ok := s.sessionMgr.Get(sid)
			if !ok {
				t.Fatal("missing warm runtime")
			}
			run := newResponseRun("idle-recheck", sid, idleTestPrevious(t, store, sid), "test-model", time.Now().Unix(), nil)
			run.ownerWeb, run.idleContextPolicy = true, wire.ParseIdleContextPolicy(json.RawMessage(testIdlePolicy))
			s.configureResponseRunRevision(run, sid)
			owner := s.responseOwnerID()
			lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{SessionID: sid, ResponseID: run.id, OwnerInstanceID: owner, StartedRev: run.startedRev})
			if err != nil {
				t.Fatal(err)
			}
			s.configureResponseRunLifecycle(run, store, owner, lease)
			validate := run.validateLifecycle
			changed := false
			run.validateLifecycle = func() error {
				if err := validate(); err != nil {
					return err
				}
				if changed {
					return nil
				}
				// This validation runs after the eligible read and before BEGIN
				// IMMEDIATE. Inject the change after the outer lease check too.
				changed = true
				switch reason {
				case "branch":
					idleTestSQL(t, path, `INSERT INTO session_branches(child_session_id,parent_session_id,fork_after_sequence) VALUES (?,'fork-source',0)`, sid)
				case "pending", "lost lease":
					if err := store.SavePendingSteering(t.Context(), session.PendingSteering{ID: "other", SessionID: sid, Message: core.UserText("queued guidance")}); err != nil {
						t.Fatal(err)
					}
					if reason == "lost lease" {
						idleTestSQL(t, path, `UPDATE serve_response_lifecycle SET fencing_token=fencing_token+1 WHERE response_id=?`, run.id)
					}
				case "goal":
					idleTestSQL(t, path, `UPDATE sessions SET goal='{"status":"active","objective":"work"}' WHERE id=?`, sid)
				case "changed transcript":
					if err := store.AddMessage(t.Context(), sid, session.NewMessage(sid, core.UserText("intervening input"), -1)); err != nil {
						t.Fatal(err)
					}
				case "SQL error":
					idleTestSQL(t, path, `UPDATE sessions SET goal='invalid-json' WHERE id=?`, sid)
				}
				return nil
			}
			user := core.UserText("new question")
			user.ClientMessageID = "after-recheck"
			_, err = rt.RunWithEvents(withResponseRunContext(t.Context(), run), true, false, []core.Message{user}, core.Request{SessionID: sid, Model: "test-model"}, nil)
			fallback := reason == "branch" || reason == "pending" || reason == "goal"
			if !changed || (err == nil) != fallback {
				t.Fatalf("mutation reached=%v; want normal send=%v, error=%v", changed, fallback, err)
			}
			if reason == "lost lease" && !errors.Is(err, session.ErrResponseRunLeaseLost) {
				t.Fatalf("wrong lease error: %v", err)
			}
			calls := p.RecordedRequests()
			if (!fallback && len(calls) != 1) || (fallback && (len(calls) != 2 || !strings.Contains(idleTestRequestText(calls[1]), "prior question") || strings.Contains(idleTestRequestText(calls[1]), engine.SummaryPrefix))) {
				t.Fatalf("unexpected fallback provider requests: %d", len(calls))
			}
			rows, err := store.GetMessages(t.Context(), sid, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var openings int
			for _, row := range rows {
				if session.IsInternalCompactionSummaryMessage(row) {
					t.Fatal("recheck persisted an idle cut")
				}
				if row.ClientMessageID == user.ClientMessageID {
					openings++
				}
			}
			if (fallback && openings != 1) || (!fallback && openings != 0) {
				t.Fatalf("fallback=%v but %d openings persisted", fallback, openings)
			}
		})
	}
}
