package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/restart"
)

const testRecallRead = core.SessionReadToolName
const testRecallSearch = core.SessionSearchToolName

var testRecallArgs = json.RawMessage(`{}`)

type codeRecallTestTool struct {
	recallTestTool
	denyScope func() bool
}

func (t codeRecallTestTool) CodeModeExposure() core.CodeModeExposure {
	return core.CodeModeExposure{Allowed: true}
}

func (t codeRecallTestTool) RecallSpec(ctx context.Context, id string) (core.ToolSpec, bool) {
	if t.denyScope != nil && t.denyScope() {
		return core.ToolSpec{}, false
	}
	return t.recallTestTool.RecallSpec(ctx, id)
}

func registerCodeRecallTools(t *testing.T, e *Engine, execute func(context.Context) (core.ToolOutput, error), denyScope func() bool) {
	t.Helper()
	for _, name := range []string{testRecallRead, testRecallSearch} {
		if err := e.RegisterTool(codeRecallTestTool{recallTestTool{name: name, execute: execute}, denyScope}); err != nil {
			t.Fatal(err)
		}
	}
}

func codeRecallTestContext(t *testing.T, e *Engine, binding *recallTestBinding, req core.Request) context.Context {
	t.Helper()
	req.SessionID = "chat"
	ctx := core.ContextWithSessionID(binding.context(t), req.SessionID)
	ctx = scopeRecallRun(ctx, req, core.Capabilities{ToolCalls: true})
	e.prepareRunProviderRequest(ctx, req, recallRunFrom(ctx), false)
	return ctx
}

func prepareTestCodeRecall(e *Engine, ctx context.Context, caller string) context.Context {
	spawn := lifecycleCodeTestTool{codeTestTool{name: codemode.ExecToolName}}
	return e.prepareCodeRecallAdmission(ctx, core.ToolCall{Name: codemode.ExecToolName, Caller: caller}, spawn)
}

func admitTestCodeRecall(t *testing.T, e *Engine, ctx context.Context) *nestedCell {
	t.Helper()
	cell, err := e.admitCodeCellFor(ctx, "script", corestream.Sender{}, codemode.ExecToolName, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cell.Close)
	return cell
}

func assertRecallCallError(t *testing.T, err error, code, status string) {
	t.Helper()
	var got *codemode.Error
	if !errors.As(err, &got) || got.Code != code || got.Outcome != status {
		t.Fatalf("call error = %+v, want code=%s outcome=%s", err, code, status)
	}
}

func TestCodeModeRecallAdmissionUsesOfferedScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{name: "both scoped", want: []string{testRecallRead, testRecallSearch}},
		{name: "only read requested", want: []string{testRecallRead}},
		{name: "only read offered", want: []string{testRecallRead}},
		{name: "not offered"},
		{name: "ephemeral"},
		{name: "unbound"},
		{name: "wrong session"},
		{name: "wrong run"},
		{name: "native programmatic caller"},
		{name: "not preflighted"},
		{name: "registry replaced after preflight", want: []string{testRecallSearch}},
		{name: "disallowed after preflight", want: []string{testRecallSearch}},
		{name: "host direct-only", want: []string{testRecallSearch}},
		{name: "expired"},
		{name: "legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodeEngine()
			registerCodeRecallTools(t, e, nil, nil)
			binding := &recallTestBinding{id: "chat", current: true}
			req := core.Request{Tools: e.Tools().AllSpecs()}
			if tc.name == "only read requested" {
				req.Tools = []core.ToolSpec{{Name: testRecallRead}}
			}
			req.Ephemeral = tc.name == "ephemeral"
			if tc.name == "unbound" {
				binding.id = ""
			}
			ctx := codeRecallTestContext(t, e, binding, req)
			caller := "direct"
			switch tc.name {
			case "only read offered":
				recallRunFrom(ctx).offered.Store(uint32(recallRead))
			case "not offered":
				recallRunFrom(ctx).offered.Store(0)
			case "native programmatic caller":
				caller = "programmatic"
			}
			if tc.name != "not preflighted" {
				ctx = prepareTestCodeRecall(e, ctx, caller)
			}
			switch tc.name {
			case "wrong session":
				ctx = core.ContextWithSessionID(ctx, "other")
			case "wrong run":
				newRun := &recallRun{sessionID: "chat", requested: recallBoth}
				newRun.offered.Store(uint32(recallBoth))
				ctx = context.WithValue(ctx, recallRunKey{}, newRun)
			case "registry replaced after preflight":
				if err := e.RegisterTool(codeRecallTestTool{recallTestTool: recallTestTool{name: testRecallRead}}); err != nil {
					t.Fatal(err)
				}
			case "disallowed after preflight":
				e.SetAllowedToolsFilter([]string{codemode.ExecToolName, testRecallSearch})
			case "host direct-only":
				e.SetCodeModeDirectOnly([]string{testRecallRead})
			case "expired":
				e.endRecallRun(recallRunFrom(ctx))
			}
			var cell *nestedCell
			if tc.name == "legacy" {
				var err error
				cell, err = e.admitCodeCell(ctx, "legacy", corestream.Sender{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(cell.Close)
			} else {
				cell = admitTestCodeRecall(t, e, ctx)
			}
			var got []string
			for _, name := range cell.Names() {
				if recallToolBit(name) != 0 {
					got = append(got, name)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("cell recall roster = %v, want %v", got, tc.want)
			}
			if slices.Contains(got, testRecallRead) {
				raw, err := cell.Describe(ctx, []string{testRecallRead})
				if err != nil || !strings.Contains(string(raw), `"enum":["conversation","prompts","tools"]`) || strings.Contains(string(raw), "placeholder") {
					t.Fatalf("Describe returned %s, %v instead of the scoped schema", raw, err)
				}
			}
		})
	}
}

func TestCodeModeRecallSchemaChangesFailClosed(t *testing.T) {
	e := newCodeEngine()
	registerCodeRecallTools(t, e, func(context.Context) (core.ToolOutput, error) {
		t.Error("recall dispatched after scope changed")
		return core.ToolOutput{}, nil
	}, nil)
	binding := &recallTestBinding{id: "chat", history: true}
	ctx := codeRecallTestContext(t, e, binding, core.Request{Tools: e.Tools().AllSpecs()})
	cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
	raw, err := cell.Describe(ctx, []string{testRecallRead})
	if err != nil || !strings.Contains(string(raw), "scoped history only") || strings.Contains(string(raw), "prompts") {
		t.Fatalf("history-only description: %s, %v", raw, err)
	}
	binding.current = true
	_, err = cell.Call(ctx, testRecallRead, testRecallArgs)
	assertRecallCallError(t, err, "schema_changed", "not_dispatched")
	binding.current, binding.history = false, false
	_, err = cell.Call(ctx, testRecallRead, testRecallArgs)
	assertRecallCallError(t, err, "permission_denied", "not_dispatched")
	if cell.recallTainted.Load() {
		t.Error("rejected calls tainted the cell")
	}
}

func TestCodeModeRecallRechecksAfterPermit(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "offered bit revoked"
		if expire {
			name = "run expired"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newCodeEngine()
				registerCodeRecallTools(t, e, func(context.Context) (core.ToolOutput, error) {
					t.Error("recall called after revocation")
					return core.ToolOutput{}, nil
				}, nil)
				ctx := codeRecallTestContext(t, e, &recallTestBinding{id: "chat", current: true}, core.Request{Tools: e.Tools().AllSpecs()})
				cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
				cell.permits = make(chan struct{}, 1)
				cell.permits <- struct{}{}
				done := make(chan error, 1)
				go func() {
					_, err := cell.Call(ctx, testRecallRead, testRecallArgs)
					done <- err
				}()
				synctest.Wait()
				if cell.waiting != 1 {
					t.Errorf("call did not wait for a permit: %d waiting", cell.waiting)
				}
				code := "permission_denied"
				if expire {
					e.endRecallRun(recallRunFrom(ctx))
					code = recallExpiredCode
				} else {
					recallRunFrom(ctx).offered.Store(uint32(recallSearch))
				}
				<-cell.permits
				assertRecallCallError(t, <-done, code, "not_dispatched")
				if cell.recallTainted.Load() {
					t.Error("call that waited but never dispatched tainted the cell")
				}
			})
		})
	}
}

func TestCodeModeRecallRechecksInToolWorker(t *testing.T) {
	e := newCodeEngine()
	var lookups atomic.Int32
	registerCodeRecallTools(t, e, func(context.Context) (core.ToolOutput, error) {
		t.Error("recall dispatched after scope revoked at execution")
		return core.ToolOutput{}, nil
	}, func() bool { return lookups.Add(1) == 3 })
	ctx := codeRecallTestContext(t, e, &recallTestBinding{id: "chat", current: true}, core.Request{Tools: e.Tools().AllSpecs()})
	cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
	lookups.Store(0)
	_, err := cell.Call(ctx, testRecallRead, testRecallArgs)
	assertRecallCallError(t, err, "permission_denied", "not_dispatched")
}

func TestCodeModeRecallDiscardsResultRacingExpiry(t *testing.T) {
	e := newCodeEngine()
	registerCodeRecallTools(t, e, func(ctx context.Context) (core.ToolOutput, error) {
		e.endRecallRun(recallRunFrom(ctx))
		return core.TextOutput("private passage"), nil
	}, nil)
	ctx := codeRecallTestContext(t, e, &recallTestBinding{id: "chat", current: true}, core.Request{Tools: e.Tools().AllSpecs()})
	cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
	raw, err := cell.Call(ctx, testRecallRead, testRecallArgs)
	assertRecallCallError(t, err, recallExpiredCode, "completed")
	if raw != nil || !cell.recallTainted.Load() {
		t.Fatalf("late result = %q, tainted=%v", raw, cell.recallTainted.Load())
	}
	_, err = cell.Call(ctx, testRecallSearch, testRecallArgs)
	assertRecallCallError(t, err, recallExpiredCode, "not_dispatched")
}

func TestCodeModeRecallCallCapSharedByBothTools(t *testing.T) {
	e := newCodeEngine()
	e.maxToolOutputChars = 512
	var executed atomic.Int32
	registerCodeRecallTools(t, e, func(ctx context.Context) (core.ToolOutput, error) {
		executed.Add(1)
		if limit := core.RecallOutputLimit(ctx); limit != 512 {
			t.Errorf("recall output budget = %d, want 512", limit)
		}
		return core.TextOutput(`{"items":[]}`), nil
	}, nil)
	ctx := codeRecallTestContext(t, e, &recallTestBinding{id: "chat", current: true}, core.Request{Tools: e.Tools().AllSpecs()})
	cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
	if _, err := cell.Call(ctx, testRecallSearch, testRecallArgs); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := cell.Call(ctx, testRecallRead, testRecallArgs)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	denied := 0
	for err := range results {
		if err != nil {
			assertRecallCallError(t, err, "call_limit", "not_dispatched")
			denied++
		}
	}
	if executed.Load() != 16 || denied != 5 {
		t.Errorf("got %d dispatched and %d denied, want 16 dispatched and 5 denied", executed.Load(), denied)
	}
}

func TestCodeModeRecallExpiresAtStreamWorkerExit(t *testing.T) {
	for _, path := range []string{"success", "provider error", "close"} {
		t.Run(path, func(t *testing.T) {
			const chat = "chat"
			runs := make(chan *recallRun, 1)
			providerErr := errors.New("fixture provider failure")
			p := newLifecycleProvider(func(ctx context.Context, _ int, _ core.Request) (core.Stream, error) {
				runs <- recallRunFrom(ctx)
				switch path {
				case "provider error":
					return nil, providerErr
				case "close":
					<-ctx.Done()
					return nil, ctx.Err()
				default:
					return &sliceStream{events: []core.Event{{Type: core.EventTextDelta, Text: "done"}}}, nil
				}
			})
			e := NewEngine(p, nil)
			registerCodeRecallTools(t, e, nil, nil)
			ctx := (&recallTestBinding{id: chat, current: true}).context(t)
			stream, err := e.Stream(ctx, core.Request{SessionID: chat, Tools: e.Tools().AllSpecs(), Messages: []core.Message{core.UserText("check recall scope")}})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			run := <-runs
			if run == nil || recallTools(run.offered.Load()) != recallBoth {
				t.Fatalf("provider received no recall admission: %+v", run)
			}
			if path == "close" {
				if run.ended.Load() {
					t.Fatal("recall expired while provider was still live")
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				err := drainStreamErr(t, stream)
				if path == "success" && err != nil || path == "provider error" && !errors.Is(err, providerErr) {
					t.Fatalf("unexpected stream outcome: %v", err)
				}
			}
			if !run.ended.Load() {
				t.Fatal("engine stopped without expiring its recall admission")
			}
		})
	}
}

func TestCodeModeRecallExpiresOnSuspension(t *testing.T) {
	reloader := &restart.Coordinator{}
	ctx, release, err := reloader.Root(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, closeTask := reloader.NewTask(ctx)
	defer closeTask()
	unbind, err := reloader.Bind(ctx, func(context.Context) error { return errors.New("fixture replacement") })
	if err != nil {
		t.Fatal(err)
	}
	defer unbind()

	const chat = "chat"
	var run *recallRun
	p := newLifecycleProvider(func(ctx context.Context, _ int, _ core.Request) (core.Stream, error) {
		run = recallRunFrom(ctx)
		return &sliceStream{events: []core.Event{
			{Type: core.EventTextDelta, Text: "working"},
			{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "recall", Name: testRecallRead, Arguments: testRecallArgs}},
		}}, nil
	})
	e := NewEngine(p, nil)
	registerCodeRecallTools(t, e, nil, nil)
	e.SetResponseCompletedCallback(func(context.Context, int, core.Message, core.TurnMetrics) error {
		reloader.Request()
		return nil
	})
	ctx = context.WithValue(ctx, recallTestBindingKey{}, &recallTestBinding{id: chat, current: true})
	stream, err := e.Stream(ctx, core.Request{SessionID: chat, Tools: e.Tools().AllSpecs(), Messages: []core.Message{core.UserText("look back")}})
	if err != nil {
		t.Fatal(err)
	}
	continuation := readSuspension(t, stream)
	if !slices.Equal(continuation.PendingRecallTools, []string{testRecallRead}) {
		t.Errorf("pending recall = %v", continuation.PendingRecallTools)
	}
	if run == nil || !run.ended.Load() {
		t.Fatal("suspension did not expire the original recall admission")
	}
}

func TestCodeModeRecallIsNotAStaticModuleDependency(t *testing.T) {
	e := newCodeEngine()
	registerCodeRecallTools(t, e, nil, nil)
	if err := e.AdmitCodeModule("recap", nil, []string{testRecallRead}, func() bool { return true }); err == nil {
		t.Fatal("turn-scoped recall admitted as a static module requirement")
	}
}

func TestCodeModeRecallTaintNarrowsPreviouslyReboundEvents(t *testing.T) {
	e := newCodeEngine()
	registerCodeRecallTools(t, e, nil, nil)
	binding := &recallTestBinding{id: "chat", current: true}
	req := core.Request{Tools: e.Tools().AllSpecs()}
	ctx := codeRecallTestContext(t, e, binding, req)
	cell := admitTestCodeRecall(t, e, prepareTestCodeRecall(e, ctx, ""))
	newSender := func(ctx context.Context) corestream.Sender {
		ready := make(chan corestream.Sender, 1)
		stream := corestream.New(ctx, func(ctx context.Context, send corestream.Sender) error {
			ready <- send
			<-ctx.Done()
			return nil
		})
		t.Cleanup(func() { _ = stream.Close() })
		return <-ready
	}
	other := codeRecallTestContext(t, e, binding, req)
	cell.bindSender(newSender(other))
	if cell.currentSender().Chan() == nil {
		t.Fatal("untainted events cannot rebind")
	}
	if _, err := cell.Call(ctx, testRecallRead, testRecallArgs); err != nil {
		t.Fatal(err)
	}
	if cell.currentSender().Chan() != nil {
		t.Fatal("events would reach a different run after taint")
	}
	cell.bindSender(newSender(ctx))
	if cell.currentSender().Chan() == nil {
		t.Fatal("tainted events were hidden from the owning run")
	}
	e.endRecallRun(recallRunFrom(ctx))
	if cell.currentSender().Chan() != nil {
		t.Fatal("events would reach the ended run")
	}
}
