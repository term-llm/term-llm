package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/ui"
)

var stopTestCtrlC = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
var stopTestEscape = tea.KeyPressMsg{Code: tea.KeyEsc}
var stopTestEnter = tea.KeyPressMsg{Code: tea.KeyEnter}

func waitChatStop(t *testing.T, m *Model) {
	t.Helper()
	stop := m.currentChatStop()
	if stop == nil {
		t.Fatal("Stop did not register")
	}
	waitBarrierSignal(t, stop.Done)
	if stop.Err != nil {
		t.Fatal(stop.Err)
	}
}

func startStopTestCell(t *testing.T, eng *engine.Engine, id string) (context.Context, string) {
	t.Helper()
	ctx := core.ContextWithSessionID(t.Context(), id)
	cell, err := eng.ExecCodeMode(ctx, `for(let i=0;i<60;i++) await sleep(1000)`, time.Millisecond, 0)
	if err != nil || cell.IsError || cell.CellID == "" || !eng.HasLiveCodeModeCells(id) {
		t.Fatalf("start cell: %+v %v", cell, err)
	}
	return ctx, cell.CellID
}

func requireStoppedCell(t *testing.T, eng *engine.Engine, ctx context.Context, id string) {
	t.Helper()
	cell, err := eng.WaitCodeMode(ctx, id, 0, 0)
	if err != nil || cell.Status != "cancelled" {
		t.Fatalf("cell remained live: %+v %v", cell, err)
	}
}

func TestChatStopKeysCancelDetachedCellAndKeepGuidanceSeparate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     tea.KeyPressMsg
		command string
		queued  bool
		idle    bool
	}{
		{name: "ctrl-c", key: stopTestCtrlC, queued: true},
		{name: "escape", key: stopTestEscape},
		{name: "stop", key: stopTestEnter, command: "/stop", queued: true},
		{name: "cancel", key: stopTestEnter, command: "/cancel", queued: true},
		{name: "idle-escape", key: stopTestEscape, idle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestChatModel(false)
			t.Cleanup(m.engine.CloseCodeMode)
			ctx, cell := startStopTestCell(t, m.engine, m.SessionID())
			otherCtx, otherCell := startStopTestCell(t, m.engine, "another-session")
			if !tc.idle {
				m.streaming = true
				m.engine.BeginSteeringRunForTest(true)
			}
			if tc.queued {
				m.setTextareaValue("queued while thinking")
				_, _ = m.handleKeyMsg(stopTestEnter)
				if len(m.engine.ListPendingSteering()) != 1 {
					t.Fatal("guidance not queued")
				}
			}
			m.setTextareaValue("newer draft")
			if tc.command != "" {
				m.setTextareaValue(tc.command)
			}
			m.images = []ImageAttachment{{Data: []byte("new draft attachment")}}
			_, _ = m.handleKeyMsg(tc.key)
			waitChatStop(t, m)
			requireStoppedCell(t, m.engine, ctx, cell)
			other, err := m.engine.WaitCodeMode(otherCtx, otherCell, time.Millisecond, 0)
			if err != nil || other.Status == "cancelled" {
				t.Fatalf("Stop reached another session: %+v %v", other, err)
			}
			m.restorePendingSteeringDraft()
			want := "newer draft"
			if tc.command != "" {
				want = ""
			}
			if m.textarea.Value() != want || len(m.images) != 1 || len(m.engine.ListPendingSteering()) != 0 {
				t.Fatalf("draft or executable queue changed: draft=%q images=%d queue=%+v", m.textarea.Value(), len(m.images), m.engine.ListPendingSteering())
			}
			rows := m.processUnsent().List(m.SessionID())
			if tc.queued && (len(rows) != 1 || rows[0].DisplayText != "queued while thinking") || !tc.queued && len(rows) != 0 {
				t.Fatalf("recoverable guidance = %+v", rows)
			}
		})
	}
}

func TestChatStopWinsBeforeRushCommandAdmission(t *testing.T) {
	m := newTestChatModel(false)
	manager, eng, _ := startSteeringTestRun(t, m.SessionID())
	m.SetMainRunManager(manager)
	m.engine = eng
	_ = m.attachMainRun(m.SessionID())
	defer m.detachMainRun()
	_, rush := m.handleKeyMsg(stopTestEscape)
	if rush == nil {
		t.Fatal("Rush was not requested")
	}
	m.setTextareaValue("/cancel")
	_, _ = m.handleKeyMsg(stopTestEnter)
	waitChatStop(t, m) // A delayed or dropped Rush command cannot wedge Stop.
	if msg := rush().(steeringReadyMsg); msg.err == nil {
		t.Fatal("stale Rush acquired the session after Stop")
	} else if _, next := m.Update(msg); next != nil {
		t.Fatal("stale Rush scheduled replacement")
	}
	if len(manager.unsent.List(m.SessionID())) != 2 || len(eng.ListPendingSteering()) != 0 {
		t.Fatal("pre-admission Stop did not move the entire batch to unsent")
	}
}

func TestChatStopWhileRushSettlesActualToolNeverStartsReplacement(t *testing.T) {
	m := newTestChatModel(true)
	tool := &steeringUncooperativeTool{started: make(chan struct{}), release: make(chan struct{})}
	release := func() {
		select {
		case <-tool.release:
		default:
			close(tool.release)
		}
	}
	defer release()
	bridge := &steeringTestBridge{tool: tool, requests: make(chan core.Request, 3)}
	manager, eng, source := startSteeringTestRun(t, m.SessionID(), bridge)
	<-bridge.requests
	m.SetMainRunManager(manager)
	m.engine = eng
	_ = m.attachMainRun(m.SessionID())
	defer m.detachMainRun()
	t.Cleanup(eng.CloseCodeMode)
	ctx, cell := startStopTestCell(t, eng, m.SessionID())
	run := manager.runs[m.SessionID()]
	go func() {
		_, _ = bridge.execute(core.ContextWithSessionID(run.ctx, m.SessionID()), tool.Spec().Name, json.RawMessage(`{}`))
	}()
	waitBarrierSignal(t, tool.started)
	m.setTextareaValue("new draft")
	_, rush := m.handleKeyMsg(stopTestEscape)
	if rush == nil {
		t.Fatal("Escape did not start Rush")
	}
	ready := make(chan steeringReadyMsg, 1)
	go func() { ready <- rush().(steeringReadyMsg) }()
	waitBarrierSignal(t, source.Done)
	status, err := eng.WaitCodeMode(ctx, cell, 0, 0)
	if err != nil || (status.Status != "cancelling" && status.Status != "cancelled") {
		t.Fatalf("Rush did not signal detached cell: %+v %v", status, err)
	}
	_, _ = m.handleKeyMsg(stopTestEscape) // Escape now means Stop, not another Rush.
	if m.currentChatStop() == nil || m.currentChatStop().Settled() {
		t.Fatal("Stop ignored unsettled actual work")
	}
	if _, err := manager.Start(m.SessionID(), MainRunExecution{Execute: func(context.Context, func(ui.StreamEvent)) error { return nil }}); err == nil {
		t.Fatal("unrelated turn admitted over unsettled tool")
	}
	release()
	select {
	case msg := <-ready:
		if msg.err == nil {
			t.Fatal("Rush returned replacement-ready after Stop")
		}
		if _, cmd := m.Update(msg); cmd != nil {
			t.Fatal("cancelled Rush scheduled replacement")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Rush didn't reconcile after tool returned")
	}
	waitChatStop(t, m)
	requireStoppedCell(t, eng, ctx, cell)
	rows := manager.unsent.List(m.SessionID())
	if len(rows) != 2 || rows[0].DisplayText != "first" || rows[1].DisplayText != "second" || len(eng.ListPendingSteering()) != 0 || m.textarea.Value() != "new draft" || len(bridge.requests) != 0 {
		t.Fatalf("Stop timer lost, replayed or reordered guidance: %+v draft=%q provider calls=%d", rows, m.textarea.Value(), len(bridge.requests))
	}
}

func TestChatStopParksDurableGuidanceAndSuppressesPreparedWake(t *testing.T) {
	m, store, manager, coordinator := barrierFixture(t)
	old := putBarrierChild(t, store, m.SessionID(), "older-completion", "completed")
	prepared := coordinator.prepareCmd(manager, []session.AgentRun{old})().(AgentBarrierMsg)
	if prepared.err != nil || prepared.prepared == nil {
		t.Fatalf("wake not prepared: %+v", prepared)
	}
	m.engine.BeginSteeringRunForTest(true)
	queueSteeringText(m, "correction", "queued guidance")
	m.setTextareaValue("newer draft")
	m.autoSendPending = true
	m.autoSendQueue = []string{"auto-followup"}
	_, _ = m.handleKeyMsg(stopTestCtrlC)
	waitChatStop(t, m)
	if cmd := prepared.Update(m); cmd != nil {
		t.Fatal("a stale wake scheduled work after Stop settled")
	}
	if _, cmd := m.Update(autoSendMsg{}); cmd != nil || m.textarea.Value() != "newer draft" {
		t.Fatal("stale auto-send touched newer draft")
	}
	got, err := store.GetAgentRun(t.Context(), old.ID)
	if err != nil || !got.WakeSuppressed || got.Output != old.Output || !got.CollectedAt.IsZero() {
		t.Fatalf("old completion = %+v, %v", got, err)
	}
	if events, err := tools.PendingAgentBarrier(t.Context(), store, m.SessionID()); err != nil || len(events) != 0 {
		t.Fatalf("wake remains executable: %+v %v", events, err)
	}
	if pending, err := store.ListPendingSteering(t.Context(), m.SessionID()); err != nil || len(pending) != 0 {
		t.Fatalf("queue = %+v %v", pending, err)
	}
	// Drive a new, unrelated turn through the real provider path before explicit
	// recovery. No parked input should reach the model, even through history.
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("response")
	m.provider, m.engine = provider, engine.NewEngine(provider, nil)
	m.setTextareaValue("unrelated new turn")
	if _, _ = m.handleKeyMsg(stopTestEnter); m.pendingTurnLease.Load() == nil {
		t.Fatal("Stop left session unavailable")
	}
	msg := m.startStream("unrelated new turn")()
	if _, ok := msg.(mainRunStartedMsg); !ok {
		t.Fatalf("unrelated start failed: %#v", msg)
	}
	waitBarrierRun(t, manager, m.SessionID())
	requests := provider.RecordedRequests()
	if len(requests) != 1 {
		t.Fatalf("unrelated provider calls = %d", len(requests))
	}
	for _, message := range requests[0].Messages {
		if strings.Contains(core.MessageText(message), "queued guidance") {
			t.Fatal("parked steering replayed in new turn")
		}
	}
	// A new model does not have the old in-memory queue or composer.
	reopened := newTestChatModel(false)
	reopened.sess, reopened.store = m.sess, store
	if rows, err := store.ListUnsentSteering(t.Context(), m.SessionID()); err != nil || len(rows) != 1 || rows[0].ID != "correction" {
		t.Fatalf("durable unsent = %+v %v", rows, err)
	}
	reopened.setTextareaValue("current draft")
	_, _ = reopened.ExecuteCommand("/unsent 1")
	if reopened.textarea.Value() != "current draft" {
		t.Fatal("explicit recovery clobbered newer draft")
	}
	reopened.setTextareaValue("/unsent 1")
	_, _ = reopened.handleKeyMsg(stopTestEnter)
	if reopened.textarea.Value() != "queued guidance" || reopened.streaming {
		t.Fatal("recovery must restore, not send")
	}
	if rows, err := store.ListUnsentSteering(t.Context(), m.SessionID()); err != nil || len(rows) != 0 {
		t.Fatalf("recovered row still present: %+v %v", rows, err)
	}
}

type stopTestChild struct{ started, stopped chan struct{} }

func (r *stopTestChild) RunAgent(ctx context.Context, _, _ string, _ int) (tools.SpawnAgentRunResult, error) {
	close(r.started)
	<-ctx.Done()
	close(r.stopped)
	return tools.SpawnAgentRunResult{}, ctx.Err()
}

func (r *stopTestChild) RunAgentWithCallback(ctx context.Context, agent, prompt string, depth int, _ string, _ tools.SubagentEventCallback) (tools.SpawnAgentRunResult, error) {
	return r.RunAgent(ctx, agent, prompt, depth)
}

func TestChatIdleStopInterruptsNativeChildFromEarlierTurn(t *testing.T) {
	m := newTestChatModel(false)
	runner := &stopTestChild{started: make(chan struct{}), stopped: make(chan struct{})}
	spawn := tools.NewSpawnAgentTool(tools.SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	spawn.SetRunner(runner)
	t.Cleanup(func() { tools.StopAgentsForParent(m.SessionID())(context.Background()) })
	ctx := core.ContextWithSessionID(t.Context(), m.SessionID())
	out, err := spawn.Execute(ctx, json.RawMessage(`{"agent_name":"test-child","prompt":"hold","wait":0}`))
	if err != nil || out.IsError {
		t.Fatalf("spawn failed: %s %v", out.Content, err)
	}
	waitBarrierSignal(t, runner.started)
	m.setTextareaValue("/stop")
	_, _ = m.handleKeyMsg(stopTestEnter)
	waitChatStop(t, m)
	waitBarrierSignal(t, runner.stopped)
	if tools.HasRunningAgents(m.SessionID()) {
		t.Fatal("native child still active after Stop settled")
	}
	if events, err := tools.PendingAgentBarrier(ctx, nil, m.SessionID()); err != nil || len(events) != 0 {
		t.Fatalf("old child still eligible for wake: %+v %v", events, err)
	}
}
