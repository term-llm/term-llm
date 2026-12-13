package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/sessionactivity"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func newActiveTestStore(t *testing.T) *session.SQLiteStore {
	t.Helper()
	store, _ := openActiveTestStore(t)
	return store
}

func openActiveTestStore(t *testing.T) (*session.SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "active.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func createActiveTestSession(t *testing.T, store session.Store, id, parent string) {
	t.Helper()
	if err := store.Create(t.Context(), &session.Session{ID: id, ParentID: parent, Provider: "mock", Model: "mock-model", Mode: session.ModeChat}); err != nil {
		t.Fatal(err)
	}
}

func createTimedActivityRun(t *testing.T, srv *serveServer, store *session.SQLiteStore, id, sid string, c *fakeActiveClock) *responseRun {
	t.Helper()
	r := newResponseRun(id, sid, "", "mock", c.now().Unix(), nil)
	owner := srv.responseOwnerID()
	lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{Timed: true, ResponseID: id, SessionID: sid, OwnerInstanceID: owner, StartedAt: c.now()})
	if err != nil {
		t.Fatal(err)
	}
	timeTestRun(r, c)
	srv.configureResponseRunLifecycle(r, store, owner, lease)
	if err := srv.responseRuns.create(r); err != nil {
		t.Fatal(err)
	}
	srv.responseRuns.setActiveRun(sid, id)
	return r
}

func getActiveActivity(t *testing.T, srv *serveServer, etag string) (*httptest.ResponseRecorder, sessionactivity.SessionActivityResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions/parent/activity", nil)
	req.Header.Set("If-None-Match", etag)
	rr := httptest.NewRecorder()
	srv.handleSessionActivity(rr, req, "parent", "activity")
	var got sessionactivity.SessionActivityResponse
	switch rr.Code {
	case http.StatusNotModified:
	case http.StatusOK:
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("activity status %d: %s", rr.Code, rr.Body)
	}
	return rr, got
}

type activitySessionReadHook struct {
	session.Store
	afterGet, afterList func()
}

func (s activitySessionReadHook) Get(ctx context.Context, id string) (*session.Session, error) {
	row, err := s.Store.Get(ctx, id)
	if id == "parent" && s.afterGet != nil {
		s.afterGet()
	}
	return row, err
}
func (s activitySessionReadHook) List(ctx context.Context, opts session.ListOptions) ([]session.SessionSummary, error) {
	rows, err := s.Store.List(ctx, opts)
	if opts.ParentID == "parent" && s.afterList != nil {
		s.afterList()
	}
	return rows, err
}

func TestActivityActiveSnapshotDoesNotDoubleCount(t *testing.T) {
	for _, sid := range []string{"parent", "child"} {
		t.Run(sid, func(t *testing.T) {
			store := newActiveTestStore(t)
			createActiveTestSession(t, store, "parent", "")
			createActiveTestSession(t, store, "child", "parent")
			srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
			defer srv.responseRuns.Close()
			read := func(got sessionactivity.SessionActivityResponse) *sessionactivity.ActiveTime {
				t.Helper()
				if sid == "parent" {
					return got.Active
				}
				if len(got.Agents) != 1 {
					t.Fatalf("child projection: %+v", got.Agents)
				}
				return got.Agents[0].Active
			}
			_, initial := getActiveActivity(t, srv, "")
			if read(initial) != nil {
				t.Fatal("untimed history appeared timed")
			}
			clock := newFakeActiveClock()
			first := createTimedActivityRun(t, srv, store, "first", sid, clock)
			if _, err := first.fail(nil, "fixture", "end"); err != nil {
				t.Fatal(err)
			}
			_, zero := getActiveActivity(t, srv, "")
			if active := read(zero); active == nil || active.TotalMs != 0 || active.Live != nil {
				t.Fatalf("missing credited zero: %+v", active)
			}
			clock.advance(time.Second)
			r := createTimedActivityRun(t, srv, store, "second", sid, clock)
			clock.advance(4 * time.Second)
			_, running := getActiveActivity(t, srv, "")
			if active := read(running); active == nil || active.Live == nil || active.TotalMs != 0 {
				t.Fatalf("missing live sample: %+v", active)
			}
			finalize := func() {
				if _, err := r.fail(nil, "fixture", "end"); err != nil {
					t.Fatal(err)
				}
			}
			hook := activitySessionReadHook{Store: store}
			if sid == "parent" {
				hook.afterGet = finalize
			} else {
				hook.afterList = finalize
			}
			srv.store = hook
			_, racing := getActiveActivity(t, srv, "")
			if active := read(racing); active == nil || active.TotalMs != 0 || active.Live != nil {
				t.Fatalf("mixed credited and live sample: %+v", active)
			}
			srv.store = store
			_, finished := getActiveActivity(t, srv, "")
			if active := read(finished); active == nil || active.TotalMs != 4000 || active.Live != nil {
				t.Fatalf("terminal total: %+v", active)
			}
		})
	}
}

func TestActivityActiveETagStableAcrossLeaseRenewal(t *testing.T) {
	store := newActiveTestStore(t)
	createActiveTestSession(t, store, "parent", "")
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()
	clock := newFakeActiveClock()
	run := createTimedActivityRun(t, srv, store, "active", "parent", clock)
	before, initial := getActiveActivity(t, srv, "")
	if initial.Active == nil || initial.Active.Live == nil {
		t.Fatal("no live timing")
	}
	etag := before.Header().Get("ETag")
	clock.advance(5 * time.Second)
	if polled, _ := getActiveActivity(t, srv, etag); polled.Code != http.StatusNotModified {
		t.Fatal("clock alone changed ETag")
	}
	srv.sweepAndRenewResponseLifecycle(t.Context(), store, srv.responseOwnerID())
	lease, err := store.RenewResponseRunLease(t.Context(), run.id, srv.responseOwnerID(), run.fencingToken)
	if err != nil || lease.Active == nil || lease.Active.ActiveMs != 5000 {
		t.Fatalf("renewal not checkpointed: %+v %v", lease.Active, err)
	}
	if polled, _ := getActiveActivity(t, srv, etag); polled.Code != http.StatusNotModified {
		t.Fatal("renewal changed activity ETag")
	}
	createActiveTestSession(t, store, "new-child", "parent")
	if changed, _ := getActiveActivity(t, srv, etag); changed.Code != http.StatusOK || changed.Header().Get("ETag") == etag {
		t.Fatal("child list change did not invalidate ETag")
	}
}

func expireActivityTestLease(t *testing.T, path, responseID string) {
	t.Helper()
	// Appending a prompt projects the interaction to SQLite asynchronously.
	// Let this separate writer wait for that transaction to finish.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id=?`, responseID); err != nil {
		t.Fatal(err)
	}
}

func TestActivitySuppressesOldOwnerAfterOrphanCredit(t *testing.T) {
	for _, sid := range []string{"parent", "child"} {
		t.Run(sid, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shared.db")
			open := func() *session.SQLiteStore {
				t.Helper()
				s, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: path})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				return s
			}
			oldStore, newStore := open(), open()
			createActiveTestSession(t, oldStore, "parent", "")
			createActiveTestSession(t, oldStore, "child", "parent")
			oldOwner := &serveServer{store: oldStore, responseRuns: newServeResponseRunManager()}
			defer oldOwner.responseRuns.Close()
			c := newFakeActiveClock()
			r := createTimedActivityRun(t, oldOwner, oldStore, "old-response", sid, c)
			c.advance(2 * time.Second)
			appendActivePrompt(t, r, "approval")
			oldOwner.sweepAndRenewResponseLifecycle(t.Context(), oldStore, oldOwner.responseOwnerID())
			visible := func() *sessionactivity.ActiveTime {
				t.Helper()
				_, snapshot := getActiveActivity(t, oldOwner, "")
				if sid == "parent" {
					return snapshot.Active
				}
				return snapshot.Agents[0].Active
			}
			if a := visible(); a == nil || a.Live == nil || a.TotalMs != 0 {
				t.Fatalf("wanted uncredited live sample: %+v", a)
			}
			expireActivityTestLease(t, path, r.id)
			recovered, err := newStore.RecoverExpiredResponseRuns(t.Context(), 10)
			if err != nil || len(recovered) != 1 || recovered[0].ResponseID != r.id {
				t.Fatalf("other owner recovery: %+v, %v", recovered, err)
			}
			if a := visible(); a == nil || a.TotalMs != 2000 || a.Live != nil {
				t.Fatalf("orphaned response counted again as live: %+v", a)
			}
		})
	}
}

func TestActivityActiveETagStableWithoutPauseTransition(t *testing.T) {
	store := newActiveTestStore(t)
	createActiveTestSession(t, store, "parent", "")
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()
	c := newFakeActiveClock()
	r := createTimedActivityRun(t, srv, store, "run", "parent", c)
	// Only the stopwatch could affect this Activity body; recovery-only data
	// and the parent's response event sequence are not included in it.
	r.mu.Lock()
	r.recoveryEvents = append(r.recoveryEvents, responseRunRecoveryEvent{Event: "response.model_swap.progress", Payload: map[string]any{"id": "progress"}})
	r.mu.Unlock()
	running, _ := getActiveActivity(t, srv, "")
	c.advance(time.Second)
	r.resolveRecoveryEvent("response.model_swap.progress", "id", "progress")
	if polled, _ := getActiveActivity(t, srv, running.Header().Get("ETag")); polled.Code != http.StatusNotModified {
		t.Error("removing non-interaction recovery churned Activity")
	}
	c.advance(time.Second)
	r.resolveApprovalRecovery("nonexistent")
	if polled, _ := getActiveActivity(t, srv, running.Header().Get("ETag")); polled.Code != http.StatusNotModified {
		t.Error("no-op resolve churned Activity")
	}
	appendActivePrompt(t, r, "approval")
	paused, body := getActiveActivity(t, srv, "")
	if body.Active == nil || body.Active.Live == nil || !body.Active.Live.Blocked || paused.Header().Get("ETag") == running.Header().Get("ETag") {
		t.Fatal("first prompt did not pause Activity")
	}
	c.advance(time.Second)
	appendActivePrompt(t, r, "ask_user")
	if polled, _ := getActiveActivity(t, srv, paused.Header().Get("ETag")); polled.Code != http.StatusNotModified {
		t.Error("overlapping prompt churned Activity")
	}
}

func TestActivityShowsDirectReplyInChildSessionAsLive(t *testing.T) {
	store := newActiveTestStore(t)
	createActiveTestSession(t, store, "parent", "")
	createActiveTestSession(t, store, "child", "parent")
	// A finished subagent has no delegated handle when its user starts an
	// ordinary reply. Durable session status can still describe the old run.
	if err := store.UpdateStatus(t.Context(), "child", session.StatusError); err != nil {
		t.Fatal(err)
	}
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()
	clock := newFakeActiveClock()
	r := createTimedActivityRun(t, srv, store, "direct-reply", "child", clock)
	_, activity := getActiveActivity(t, srv, "")
	if len(activity.Agents) != 1 {
		t.Fatalf("expected one child: %+v", activity.Agents)
	}
	child := activity.Agents[0]
	if child.Active == nil || child.Active.Live == nil || !child.Live || child.EndedAt != 0 || child.State != session.StatusActive || child.Attention || child.Steerable || child.ChildRunID != "" {
		t.Fatalf("direct reply should be live without a delegated handle: %+v", child)
	}
	clock.advance(time.Second)
	// Cancellation freezes the sample before the worker persists its result.
	r.freezeActive()
	_, activity = getActiveActivity(t, srv, "")
	child = activity.Agents[0]
	if !child.Live || child.State != session.StatusActive || child.EndedAt != 0 || child.Attention || child.Active != nil {
		t.Errorf("frozen reply should remain live without an uncredited sample: %+v", child)
	}
	if _, err := r.fail(nil, "fixture", "failed"); err != nil {
		t.Fatal(err)
	}
	_, activity = getActiveActivity(t, srv, "")
	child = activity.Agents[0]
	if child.Live || child.EndedAt == 0 || child.Active == nil || child.Active.Live != nil || child.Active.TotalMs != 1000 {
		t.Fatalf("settled direct reply should not look live: %+v", child)
	}
}

func TestActivityPreAnchorLiveRunDoesNotCountTowardTurn(t *testing.T) {
	store, path := openActiveTestStore(t)
	createActiveTestSession(t, store, "parent", "")
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()
	clock := newFakeActiveClock()
	old := createTimedActivityRun(t, srv, store, "prior-run", "parent", clock)
	clock.advance(2 * time.Second)
	appendActivePrompt(t, old, "approval")
	// Simulate a successor admitting a new turn while the old process has not
	// yet finalized its expired response. After the successor completes, the
	// prior run is the newest remaining running fence, and may still be polled.
	expireActivityTestLease(t, path, old.id)
	lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{Timed: true, StartsTurn: true, ResponseID: "new-turn", SessionID: "parent", OwnerInstanceID: "new-owner", StartedAt: clock.now()})
	if err != nil {
		t.Fatal(err)
	}
	fresh := session.ResponseRunTerminal{ResponseID: lease.ResponseID, OwnerInstanceID: "new-owner", FencingToken: lease.FencingToken, Outcome: session.ResponseRunCompleted, Active: &session.ResponseRunActiveCheckpoint{ActiveMs: 500, ActiveSeq: 1}}
	// The anchor run itself must not carry before_turn, even when polled live.
	successor := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer successor.responseRuns.Close()
	current := newResponseRun(lease.ResponseID, "parent", "", "mock", clock.now().Unix(), nil)
	timeTestRun(current, clock)
	successor.configureResponseRunLifecycle(current, store, "new-owner", lease)
	if err := successor.responseRuns.create(current); err != nil {
		t.Fatal(err)
	}
	successor.responseRuns.setActiveRun("parent", current.id)
	anchor, _ := getActiveActivity(t, successor, "")
	if _, exists := readLiveBeforeTurn(t, anchor); exists {
		t.Fatal("anchor run should omit before_turn")
	}
	if _, err := store.FinalizeResponseRun(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}

	rr, before := getActiveActivity(t, srv, "")
	beforeTurn, present := readLiveBeforeTurn(t, rr)
	if before.Active == nil || before.Active.Live == nil || before.Active.Live.ActiveMs != 2000 || !beforeTurn || !present {
		t.Fatalf("prior run must be exposed as pre-anchor work: %s", rr.Body)
	}
	turnMs := before.Active.TotalMs - before.Active.TurnBaseMs
	if !beforeTurn {
		turnMs += before.Active.Live.ActiveMs
	}
	if _, err := old.fail(nil, "fixture", "settle previous run"); err != nil {
		t.Fatal(err)
	}
	_, after := getActiveActivity(t, srv, "")
	if after.Active == nil || after.Active.Live != nil || after.Active.TotalMs != 2500 || after.Active.TurnBaseMs != 2000 || after.Active.TotalMs-after.Active.TurnBaseMs != turnMs || turnMs != 500 {
		t.Fatalf("turn changed after late credit: before=%+v after=%+v", before.Active, after.Active)
	}
}

func readLiveBeforeTurn(t *testing.T, rr *httptest.ResponseRecorder) (before, present bool) {
	t.Helper()
	var data struct {
		Active struct {
			Live map[string]json.RawMessage `json:"live"`
		} `json:"active"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.Active.Live == nil {
		t.Fatalf("wanted live sample: %s", rr.Body)
	}
	if raw, ok := data.Active.Live["before_turn"]; ok {
		if err := json.Unmarshal(raw, &before); err != nil {
			t.Fatal(err)
		}
		return before, true
	}
	return false, false
}

func TestActivityDirectReplyIgnoresFinishedHandleStart(t *testing.T) {
	store := newActiveTestStore(t)
	createActiveTestSession(t, store, "parent", "")
	createActiveTestSession(t, store, "child", "parent")
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()
	clock := newFakeActiveClock()
	registry := srv.ensureChildRuns()
	// A projection may read a finished handle between marking it finished and
	// deleting it from the registry (or after lookup raced with release).
	registry.byChild["child"] = &childRunHandle{srv: srv, childSessionID: "child", startedAt: clock.now().Add(-time.Minute).UnixMilli(), finished: true}
	r := createTimedActivityRun(t, srv, store, "direct-reply", "child", clock)
	_, activity := getActiveActivity(t, srv, "")
	child := activity.Agents[0]
	if !child.Live || child.StartedAt != r.created*1000 || child.ApproximateTimes {
		t.Fatalf("direct reply start overwritten by an old handle: %+v", child)
	}
}

func TestActivityProjectsDirectChildQuestions(t *testing.T) {
	for _, delegated := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(delegated), func(t *testing.T) {
			store := newActiveTestStore(t)
			createActiveTestSession(t, store, "parent", "")
			createActiveTestSession(t, store, "child", "parent")
			mgr := newServeSessionManager(time.Minute, 4, nil)
			defer mgr.Close()
			rt := &serveRuntime{}
			putTestSession(mgr, "child", rt)
			srv := &serveServer{store: store, responseRuns: newServeResponseRunManager(), sessionMgr: mgr}
			defer srv.responseRuns.Close()
			clock := newFakeActiveClock()
			r := createTimedActivityRun(t, srv, store, "direct-reply", "child", clock)
			if delegated != 0 {
				srv.ensureChildRuns().byChild["child"] = &childRunHandle{srv: srv, childSessionID: "child", pendingAsks: delegated}
			}
			rt.prepareAskUser("ask", []tools.AskUserQuestion{{Question: "Which version?"}})
			appendActivePrompt(t, r, "ask_user")
			_, activity := getActiveActivity(t, srv, "")
			child := activity.Agents[0]
			if !child.Live || !child.Attention || child.PendingAsks != max(1, delegated) || child.Active == nil || child.Active.Live == nil || !child.Active.Live.Blocked {
				t.Fatalf("child question was not projected: %+v", child)
			}
		})
	}
}
