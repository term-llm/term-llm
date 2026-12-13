package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

func receiveWorkTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for work")
		var zero T
		return zero
	}
}

func TestInterruptSessionWorkFencesActualExecution(t *testing.T) {
	for _, mode := range []string{"engine", "scoped-bridge", "unscoped-bridge"} {
		t.Run(mode, func(t *testing.T) {
			const sid = "interrupted"
			ctx := core.ContextWithSessionID(t.Context(), sid)
			sourceCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			tool := newContextIgnoringTool(2)
			var release sync.Once
			free := func() { release.Do(func() { close(tool.release) }) }
			defer free()
			p := &steeringBridgeProvider{Provider: mockprovider.NewMockProvider("bridge")}
			e := NewEngine(p, nil)
			e.RegisterTool(tool)
			call := func(ctx context.Context) error {
				args := json.RawMessage(`{}`)
				if mode != "engine" {
					_, err := p.execute(ctx, tool.Spec().Name, args)
					return err
				}
				_, err, _ := e.executeToolWithCancellation(ctx, tool, args)
				return err
			}
			if mode == "unscoped-bridge" {
				sourceCtx = core.ContextWithSessionID(sourceCtx, "")
			}
			result := make(chan error, 1)
			go func() { result <- call(sourceCtx) }()
			receiveWorkTest(t, tool.started)
			cancel()
			if mode == "engine" && !errors.Is(receiveWorkTest(t, result), context.Canceled) {
				t.Fatal("engine did not return synthetic cancellation")
			}
			if e.SessionWorkSettling(sid) {
				t.Fatal("ordinary run cancellation installed the Stop fence")
			}
			wait := e.InterruptSessionWork(sid)
			waitAgain := e.InterruptSessionWork(sid)
			if !e.SessionWorkSettling(sid) || e.SessionWorkSettling("neighbor") {
				t.Fatal("actual execution did not install an isolated fence")
			}
			if err := wait(sourceCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled waiter: %v", err)
			}
			attempt, stopAttempt := context.WithTimeout(ctx, time.Second)
			defer stopAttempt()
			blocked := make(chan error, 1)
			go func() { blocked <- call(attempt) }()
			if err := receiveWorkTest(t, blocked); !errors.Is(err, ErrSessionWorkSettling) {
				t.Fatalf("same-session tool admitted: %v", err)
			}
			if mode == "unscoped-bridge" {
				go func() { blocked <- call(core.ContextWithSessionID(attempt, "")) }()
				if err := receiveWorkTest(t, blocked); !errors.Is(err, ErrSessionWorkSettling) {
					t.Fatalf("unscoped tool bypassed the fence: %v", err)
				}
			}
			var neighborRuns int
			neighbor := codeTestTool{name: "isolated", run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				neighborRuns++
				return core.TextOutput("isolated"), nil
			}}
			_, err, _ := e.executeToolWithCancellation(core.ContextWithSessionID(t.Context(), "neighbor"), neighbor, json.RawMessage(`{}`))
			if err != nil || neighborRuns != 1 {
				t.Fatalf("neighbor tool blocked: %v", err)
			}
			free()
			if mode == "engine" {
				// Session cleanup must be driven by completion, not a successful wait.
				e.waitActualTools()
			} else if err := receiveWorkTest(t, result); err != nil {
				t.Fatal(err)
			}
			if e.SessionWorkSettling(sid) {
				t.Fatal("fence remained after execution returned")
			}
			if err := waitAgain(sourceCtx); err != nil {
				t.Fatalf("second waiter did not share settlement: %v", err)
			}
			if err := wait(sourceCtx); err != nil {
				t.Fatalf("waiter could not retry after cancellation: %v", err)
			}
			if err := call(ctx); err != nil {
				t.Fatalf("new work was not admitted after settlement: %v", err)
			}
		})
	}
}

func TestInterruptSessionWorkDrainsDetachedCellLeases(t *testing.T) {
	e := newFastSettleCodeEngine()
	t.Cleanup(e.CloseCodeMode)
	ctx := asyncCodeContext("owner", "old-turn")
	neighborCtx := asyncCodeContext("neighbor", "neighbor-turn")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free()
	e.RegisterTool(codeTestTool{name: "stubborn", run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
		close(started)
		<-release
		return core.TextOutput("settled"), nil
	}})
	oldCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	old, err := e.ExecCodeMode(oldCtx, `store('discard', 1); await tools.stubborn({});`, 0, 0)
	if err != nil || old.IsError {
		t.Fatalf("start detached script: %+v, %v", old, err)
	}
	receiveWorkTest(t, started)
	disconnect()
	if !e.HasLiveCodeModeCells("owner") || e.SessionWorkSettling("owner") {
		t.Fatal("disconnect acted as Stop")
	}
	neighbor, err := e.ExecCodeMode(neighborCtx, `for (let i = 0; i < 60; i++) await sleep(1000);`, 0, 0)
	if err != nil || neighbor.IsError {
		t.Fatalf("start neighbor: %+v, %v", neighbor, err)
	}

	wait := e.InterruptSessionWork("owner")
	final := awaitCodeModeTerminal(t, e, ctx, old)
	if final.Status != "cancelled" || final.StateCommitted || len(final.UnsettledCalls) != 1 {
		t.Fatalf("interrupt did not retain an uncertain receipt without committing state: %+v", final)
	}
	if err := wait(oldCtx); !errors.Is(err, context.Canceled) || !e.SessionWorkSettling("owner") {
		t.Fatalf("terminal cell receipt released its actual capacity: %v", err)
	}
	blocked, err := e.ExecCodeMode(ctx, `store('should-not-start', true);`, 0, 0)
	if err != nil || blocked.ErrorCode != "session_work_settling" || blocked.CellID != "" {
		t.Fatalf("new script admitted while quarantined: %+v, %v", blocked, err)
	}
	free()
	deadline, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := wait(deadline); err != nil {
		t.Fatal(err)
	}
	if e.SessionWorkSettling("owner") || e.HasLiveCodeModeCells("owner") {
		t.Fatal("settled script did not release fence and capacity")
	}
	if view, err := e.WaitCodeMode(neighborCtx, neighbor.CellID, 0, 0); err != nil || isCodeModeTerminal(view.Status) {
		t.Fatalf("interruption affected another session: %+v, %v", view, err)
	}
	if err := e.InterruptSessionWork("neighbor")(deadline); err != nil {
		t.Fatalf("cell without tools did not settle: %v", err)
	}
	stopped := awaitCodeModeTerminal(t, e, neighborCtx, neighbor)
	if stopped.Status != "cancelled" {
		t.Fatalf("idle script was not interrupted: %+v", stopped)
	}
}

func TestInterruptSessionWorkFencesSourceBeforeToolStarts(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free()
	p := &fakeProvider{script: func(int, core.Request) []core.Event {
		started <- struct{}{}
		<-release
		return []core.Event{{Type: core.EventDone}}
	}}
	e := NewEngine(p, nil)
	ctx, cancelSource := context.WithCancel(t.Context())
	defer cancelSource()
	req := core.Request{SessionID: "source"}
	s, err := e.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	receiveWorkTest(t, started)
	wait := e.InterruptSessionWork("source")
	if !e.SessionWorkSettling("source") {
		t.Fatal("source could still open its first tool after interruption")
	}
	if stream, err := e.Stream(t.Context(), req); !errors.Is(err, ErrSessionWorkSettling) {
		free()
		if stream != nil {
			stream.Close()
		}
		t.Fatalf("new stream admitted before source stopped: %v", err)
	}
	cancelSource()
	free()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := wait(deadline); err != nil || e.SessionWorkSettling("source") {
		t.Fatalf("stopped source did not release fence: %v", err)
	}
}

func TestParkSteeringFreezeDoesNotCommitOrReplay(t *testing.T) {
	e := NewEngine(&fakeProvider{}, nil)
	e.beginSteeringRun(true)
	entry := QueuedSteering{ID: "parked", Message: core.UserText("park me"), Origin: SteeringOriginUser}
	e.QueueSteering(entry)
	ctx := core.ContextWithSessionID(t.Context(), "owner")
	done, err := e.beginToolWork(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	owner := SteeringTransition{OperationID: "rush", Fence: 2}
	if _, err := e.FreezeSteering(owner); err != nil {
		t.Fatal(err)
	}
	if e.ParkSteeringFreeze(SteeringTransition{OperationID: "rush", Fence: 1}) || !e.SteeringTransitioning() {
		t.Fatal("stale owner parked the queue")
	}
	_ = e.InterruptSessionWork("owner")
	if !e.ParkSteeringFreeze(owner) || e.ReleaseSteeringFreeze(owner, true) {
		t.Fatal("park did not release the owner")
	}
	if e.SteeringTransitioning() || len(e.DrainSteering()) != 0 {
		t.Fatal("parked messages were still runnable")
	}
	if !e.SessionWorkSettling("owner") {
		t.Fatal("park released the actual execution fence")
	}
	if status, known := e.SteeringIdentityStatus(entry.ID); known {
		t.Fatalf("park marked the entry as %s", status)
	}
}
