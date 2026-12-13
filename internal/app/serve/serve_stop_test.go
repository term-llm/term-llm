package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestStopConversationAfterRuntimeReturns(t *testing.T) {
	const sid = "wake-parent"
	for _, phase := range []string{"returning", "terminal", "idle"} {
		t.Run(phase, func(t *testing.T) {
			provider := mockprovider.NewMockProvider("debug").AddTextResponse("finished")
			srv, store, rt := newAgentWakeFixture(t, provider)
			child := &stopChildRunner{entered: make(chan struct{}, 1), release: make(chan struct{})}
			spawn := tools.NewSpawnAgentTool(tools.SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
			spawn.SetRunner(&persistedStopChildRunner{stopChildRunner: child, store: store})
			defer spawn.Shutdown(t.Context())
			defer close(child.release)
			ctx := core.ContextWithCallID(core.ContextWithSessionID(t.Context(), sid), "detached")
			out, err := spawn.Execute(ctx, json.RawMessage(`{"agent_name":"developer","prompt":"owned","wait":0}`))
			if err != nil || out.IsError {
				t.Fatalf("spawn: %v %v", out, err)
			}
			select {
			case <-child.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("child did not start")
			}
			// Hold the response between runtime cleanup and its terminal event.
			here, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("answer")}, core.Request{SessionID: sid, Model: "fast"}, sid, startResponseRunOptions{onResult: func(serveRunResult, error) { close(here); <-release }})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-here:
			case <-time.After(3 * time.Second):
				t.Fatal("response did not return")
			}
			target := stopTarget{ResponseID: run.id, Epoch: run.runEpoch}
			if phase != "returning" {
				finish()
				waitActiveRunSettled(t, run)
				if phase == "idle" {
					target = stopTarget{}
				}
			}
			old := putWakeRun(t, store, "completed")
			if _, err := srv.stopConversation(ctx, sid, target); err != nil {
				t.Fatal(err)
			}
			finish()
			waitActiveRunSettled(t, run)
			waitForServeCondition(t, 3*time.Second, func() bool { return srv.responseRuns.steeringTransition(sid) == nil }, "conversation settlement")
			srv.reconcileAgentWakes(ctx)
			srv.agentWakeWG.Wait()
			if row := agentRunsByPrompt(t, store, sid)["owned"]; row.Status != "interrupted" || !row.WakeSuppressed {
				t.Fatalf("detached child: %+v", row)
			}
			row, err := store.GetAgentRun(ctx, old.ID)
			if err != nil || row.Output != old.Output || !row.WakeSuppressed || provider.CurrentTurn() != 1 {
				t.Fatalf("old result: %+v err=%v calls=%d", row, err, provider.CurrentTurn())
			}
		})
	}
}

// Unlike the provider, Execute does not exit when its context is cancelled.
type heldStopTool struct{ liveSteeringGateTool }

func (g *heldStopTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	close(g.entered)
	<-g.release
	return core.TextOutput("done"), nil
}

func TestStopWinsOnEitherSideOfSteeringAdmission(t *testing.T) {
	const sid = "wake-parent"
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("stopFirst=%t", first), func(t *testing.T) {
			gate := &heldStopTool{liveSteeringGateTool{make(chan struct{}), make(chan struct{})}}
			release := sync.OnceFunc(func() { close(gate.release) })
			p := mockprovider.NewMockProvider("debug").AddToolCall("t", gate.Spec().Name, map[string]any{}).AddTextResponse("fresh")
			srv, store, rt := newAgentWakeFixture(t, p)
			defer release()
			if err := rt.engine.RegisterTool(gate); err != nil {
				t.Fatal(err)
			}
			start := func(text string) (*responseRun, error) {
				return srv.startResponseRun(rt, true, false, []core.Message{core.UserText(text)}, core.Request{SessionID: sid, Model: "fast", Tools: []core.ToolSpec{gate.Spec()}}, sid, startResponseRunOptions{uiSession: true})
			}
			run, err := start("original")
			if err != nil {
				t.Fatal(err)
			}
			defer run.cancelRun()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("tool not started")
			}
			if _, _, err := rt.InterruptMessage(t.Context(), core.UserText("unsent text"), "unsent text", "guide", nil, interruptDeliverySteer); err != nil {
				t.Fatal(err)
			}
			rush := func(want int) {
				t.Helper()
				w := httptest.NewRecorder()
				body := fmt.Sprintf(`{"request_id":"operation","expected_response_id":%q,"expected_run_epoch":%d}`, run.id, run.runEpoch)
				srv.handleSteeringRush(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), sid, "")
				if w.Code != want {
					t.Fatalf("rush: %d %s", w.Code, w.Body)
				}
			}
			if !first {
				rush(202)
			}
			target := stopTarget{ResponseID: run.id, Epoch: run.runEpoch, RushID: "operation"}
			stale := target
			stale.Epoch++
			if _, err := srv.stopConversation(t.Context(), sid, stale); err == nil {
				t.Fatal("stale Stop accepted")
			}
			if _, err := srv.stopConversation(t.Context(), sid, target); err != nil {
				t.Fatal(err)
			}
			waitActiveRunSettled(t, run)
			if first {
				rush(409)
			} else {
				rush(200)
			}
			if _, err := start("too soon"); !errors.Is(err, errServeSessionBusy) {
				t.Fatalf("admission before Execute returned: %v", err)
			}
			release()
			waitForServeCondition(t, 3*time.Second, func() bool { return srv.responseRuns.steeringTransition(sid) == nil }, "release without reading HTTP state")
			if rows, err := store.ListUnsentSteering(t.Context(), sid); err != nil || len(rows) != 1 || rows[0].ID != "guide" {
				t.Fatalf("recovery: %+v %v", rows, err)
			}
			next, err := start("unrelated")
			if err != nil {
				t.Fatal(err)
			}
			waitActiveRunSettled(t, next)
			if _, err := srv.stopConversation(t.Context(), sid, stopTarget{ResponseID: run.id, Epoch: run.runEpoch}); err == nil {
				t.Fatal("old response stopped a later generation")
			}
			reqs := p.RecordedRequests()
			if len(reqs) != 2 {
				t.Fatalf("provider called %d times", len(reqs))
			}
			for _, msg := range reqs[1].Messages {
				if strings.Contains(core.MessageText(msg), "unsent text") {
					t.Fatal("old steering leaked into unrelated request")
				}
			}
		})
	}
}

func TestRemoveBeforeSteeringAdmission(t *testing.T) {
	const sid = "wake-parent"
	p := newGatedFirstTurnProvider(mockprovider.NewMockProvider("debug"))
	srv, store, rt := newAgentWakeFixtureWithProvider(t, p)
	run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("original")}, core.Request{SessionID: sid, Tools: []core.ToolSpec{(&echoTool{}).Spec()}}, sid, startResponseRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer run.cancelRun()
	select {
	case <-p.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("source did not start")
	}
	path := "/v1/sessions/" + sid + "/steering"
	w := httptest.NewRecorder()
	srv.handleSessionSteeringCancel(w, httptest.NewRequest("DELETE", fmt.Sprintf("%s/late?expected_response_id=%s&expected_run_epoch=%d", path, run.id, run.runEpoch), nil), sid, "late")
	if w.Code != 200 {
		t.Fatalf("early Remove: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	body := fmt.Sprintf(`{"client_message_id":"late","message":"too late","expected_response_id":%q,"expected_run_epoch":%d}`, run.id, run.runEpoch)
	srv.handleSessionInterrupt(w, httptest.NewRequest("POST", path, strings.NewReader(body)), sid)
	if w.Code != 409 || len(rt.engine.ListPendingSteering()) != 0 {
		t.Fatalf("removed message admitted: %d %s", w.Code, w.Body)
	}
	if rows, err := store.ListPendingSteering(t.Context(), sid); err != nil || len(rows) != 0 {
		t.Fatalf("durable queue %+v %v", rows, err)
	}
}
