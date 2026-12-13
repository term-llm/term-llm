package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

type recallTestBindingKey struct{}
type recallTestBinding struct {
	id      string
	current bool
	history bool
}

func (b *recallTestBinding) context(t *testing.T) context.Context {
	return context.WithValue(t.Context(), recallTestBindingKey{}, b)
}

type recallTestTool struct {
	name    string
	execute func(context.Context) (core.ToolOutput, error)
}

func (t recallTestTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Description: "placeholder"}
}

func (t recallTestTool) RecallSpec(ctx context.Context, id string) (core.ToolSpec, bool) {
	b, _ := ctx.Value(recallTestBindingKey{}).(*recallTestBinding)
	if b == nil || b.id != id || (!b.current && !b.history) {
		return core.ToolSpec{}, false
	}
	spec := core.ToolSpec{Name: t.name, Description: "scoped history only"}
	if b.current {
		spec.Description = "scoped current"
		if t.name == core.SessionReadToolName {
			spec.Schema = map[string]any{"properties": map[string]any{"view": map[string]any{"enum": []string{"conversation", "prompts", "tools"}}}}
		}
	}
	return spec, true
}

func (t recallTestTool) Preview(json.RawMessage) string { return "recall" }
func (t recallTestTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	if t.execute != nil {
		return t.execute(ctx)
	}
	return core.TextOutput(`{"items":[]}`), nil
}

func registerRecallTestTools(t *testing.T, execute func(context.Context) (core.ToolOutput, error)) *ToolRegistry {
	t.Helper()
	registry := NewToolRegistry()
	for _, name := range []string{core.SessionSearchToolName, core.SessionReadToolName} {
		if err := registry.Register(recallTestTool{name: name, execute: execute}); err != nil {
			t.Fatal(err)
		}
	}
	return registry
}

func runRecallTest(t *testing.T, e *Engine, ctx context.Context, req core.Request) {
	t.Helper()
	stream, err := e.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	drainStream(t, stream)
	_ = stream.Close()
}

func recallCueCount(messages []core.Message) int {
	n := 0
	for _, msg := range messages {
		n += strings.Count(core.MessageText(msg), recallCue)
	}
	return n
}

func assertRecallRequest(t *testing.T, req core.Request, wantSpecs []string, wantCue int) {
	t.Helper()
	var descriptions []string
	for _, spec := range req.Tools {
		if recallToolBit(spec.Name) != 0 {
			descriptions = append(descriptions, spec.Description)
		}
	}
	if !slices.Equal(descriptions, wantSpecs) {
		t.Errorf("recall schemas = %v, want %v", descriptions, wantSpecs)
	}
	if count := recallCueCount(req.Messages); count != wantCue {
		t.Errorf("recall cue count = %d, want %d", count, wantCue)
	}
	if c := req.ProviderConversation; c == nil || recallCueCount(c.Messages) != 0 || recallCueCount(c.TurnContext) != wantCue {
		t.Errorf("recall cue was not scoped to provider turn context: %+v", c)
	}
}

func TestRecallProjectsOnlyRequestedAvailableTools(t *testing.T) {
	for _, tt := range []struct {
		name                                          string
		binding                                       *recallTestBinding
		denied, onlyRead, ephemeral, noTools, resumed bool
		want                                          []string
		cue                                           int
	}{
		{name: "before compaction", binding: &recallTestBinding{id: "chat"}},
		{name: "history before compaction", binding: &recallTestBinding{id: "chat", history: true}, want: []string{"scoped history only", "scoped history only"}},
		{name: "missing binding"},
		{name: "wrong session", binding: &recallTestBinding{id: "other", current: true}},
		{name: "denied", binding: &recallTestBinding{id: "chat", current: true}, denied: true},
		{name: "only requested read", binding: &recallTestBinding{id: "chat", current: true}, onlyRead: true, want: []string{"scoped current"}},
		{name: "one shot", binding: &recallTestBinding{id: "chat", current: true}, ephemeral: true},
		{name: "provider without tool calls", binding: &recallTestBinding{id: "chat", current: true}, noTools: true},
		{name: "resume", binding: &recallTestBinding{id: "chat", current: true}, resumed: true, want: []string{"scoped current", "scoped current"}, cue: 1},
		{name: "resume after reset or revocation", binding: &recallTestBinding{id: "chat"}, resumed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakeProvider{hasCapabilities: tt.noTools, script: func(int, core.Request) []core.Event {
				return []core.Event{{Type: core.EventTextDelta, Text: "answer"}}
			}}
			registry := registerRecallTestTools(t, nil)
			e := NewEngine(p, registry)
			if tt.denied {
				e.SetAllowedToolsFilter(nil)
			}
			req := core.Request{SessionID: "chat", Ephemeral: tt.ephemeral, Messages: []core.Message{core.UserText("hello")}, Tools: registry.AllSpecs()}
			if tt.onlyRead {
				req.Tools = []core.ToolSpec{{Name: core.SessionReadToolName}}
			}
			if tt.resumed {
				req = core.Request{Resume: &core.Continuation{Request: req}}
			}
			ctx := t.Context()
			if tt.binding != nil {
				ctx = tt.binding.context(t)
			}
			runRecallTest(t, e, ctx, req)
			if len(p.calls) != 1 {
				t.Fatalf("provider calls = %d, want 1", len(p.calls))
			}
			assertRecallRequest(t, p.calls[0], tt.want, tt.cue)
		})
	}
}

func TestRecallChangesImmediatelyAfterCommittedCompaction(t *testing.T) {
	for _, tt := range []struct {
		name             string
		usage            int
		fail, persistent bool
	}{
		{name: "soft brief restores original specs", usage: 1350},
		{name: "hard compaction with pending call", usage: 1960},
		{name: "failed callback", usage: 1350, fail: true},
		{name: "persistent uses isolated compactor", usage: 1350, persistent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &recallTestBinding{id: "chat", history: true}
			p := &fakeProvider{script: func(call int, req core.Request) []core.Event {
				if call == 0 {
					return []core.Event{
						{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "pending", Name: core.SessionSearchToolName, Arguments: json.RawMessage(`{"scope":"history"}`)}},
						{Type: core.EventUsage, Use: &core.Usage{InputTokens: tt.usage, OutputTokens: 10}},
					}
				}
				if isLifecycleSummaryRequest(req) || core.MessageText(req.Messages[len(req.Messages)-1]) == ContextContinuationBriefPrompt {
					return []core.Event{{Type: core.EventTextDelta, Text: "continuation brief"}}
				}
				return []core.Event{{Type: core.EventTextDelta, Text: "answer"}, {Type: core.EventDone, HasFinalAnswer: true}}
			}}
			registry := registerRecallTestTools(t, func(ctx context.Context) (core.ToolOutput, error) {
				if ctx.Value(recallTestBindingKey{}) != b || core.SessionIDFromContext(ctx) != b.id || core.RecallOutputLimit(ctx) != 260 {
					return core.ToolOutput{}, errors.New("missing run context or output budget")
				}
				return core.TextOutput(`{"marker":"retrieved evidence"}`), nil
			})
			var provider core.Provider = p
			if tt.persistent {
				provider = &persistentFixture{fakeProvider: p}
			}
			e := NewEngine(provider, registry)
			config := DefaultCompactionConfig()
			config.SoftThresholdRatio, config.HardThresholdRatio = 0.6, 0.9
			config.MaxToolResultChars = 260
			e.SetCompaction(2048, config)
			e.SetMaxToolOutputChars(300)
			var commits, pendingResults int
			e.SetCompactionCallback(func(_ context.Context, result *CompactionResult) error {
				if tt.fail {
					return errors.New("synthetic commit failure")
				}
				if recallCueCount(result.ActiveMessages()) != 0 {
					t.Error("cue leaked into compacted messages")
				}
				commits++
				b.current = true
				return nil
			})
			e.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
				if recallCueCount(messages) != 0 {
					t.Error("cue leaked into persisted turn")
				}
				for _, msg := range messages {
					for _, part := range msg.Parts {
						if result := part.ToolResult; result != nil && result.ID == "pending" && result.Content == `{"marker":"retrieved evidence"}` {
							pendingResults++
						}
					}
				}
				return nil
			})
			req := core.Request{SessionID: b.id, Tools: registry.AllSpecs(), Messages: []core.Message{core.UserText("original request"), core.AssistantText("initial reply"), core.UserText("continue")}, MaxTurns: 4}
			if tt.persistent {
				req.Persistent = core.NewPersistentTurn()
			}
			runRecallTest(t, e, b.context(t), req)
			if len(p.calls) < 3 || pendingResults != 1 {
				t.Fatalf("calls = %d, correct pending results persisted = %d", len(p.calls), pendingResults)
			}
			historyTools := []string{"scoped history only", "scoped history only"}
			assertRecallRequest(t, p.calls[0], historyTools, 0)
			var continuations int
			for _, call := range p.calls[1:] {
				if isLifecycleSummaryRequest(call) && call.Ephemeral {
					if len(call.Tools) != 0 || recallCueCount(call.Messages) != 0 {
						t.Error("isolated helper received recall capabilities")
					}
				} else if isLifecycleSummaryRequest(call) || core.MessageText(call.Messages[len(call.Messages)-1]) == ContextContinuationBriefPrompt {
					assertRecallRequest(t, call, historyTools, 0)
					assertRecallPrefix(t, p.calls[0], call)
				} else {
					continuations++
					if tt.fail {
						assertRecallRequest(t, call, historyTools, 0)
					} else {
						assertRecallRequest(t, call, []string{"scoped current", "scoped current"}, 1)
					}
					continue
				}
				for _, msg := range call.Messages {
					for _, part := range msg.Parts {
						if strings.Contains(part.Text, "retrieved evidence") || (part.ToolResult != nil && strings.Contains(part.ToolResult.Content, "retrieved evidence")) {
							t.Error("helper received full recall result")
						}
					}
				}
			}
			if continuations != 1 || (!tt.fail && commits != 1) {
				t.Errorf("continuations = %d, commits = %d", continuations, commits)
			}
		})
	}
}

// Only the engine projects recall, even if a planner tries to introduce a name
// or leaves the unscoped placeholder in the prepared catalogue.
type recallTestPlanner struct{ core.ToolSurfacePlanner }

func (recallTestPlanner) BeginRun(context.Context, core.Provider, *core.Request, string) (string, error) {
	return "", nil
}
func (recallTestPlanner) PrepareTurn(_ context.Context, _ core.Provider, req *core.Request, _ string, _, _ int) (string, error) {
	req.Tools = append(req.Tools, core.ToolSpec{Name: core.SessionSearchToolName, Description: "planner-added"})
	return "", nil
}
func (recallTestPlanner) EndRun(string) {}

func TestRecallPlannerCannotWidenRequestedCatalogue(t *testing.T) {
	p := &fakeProvider{script: func(int, core.Request) []core.Event {
		return []core.Event{{Type: core.EventTextDelta, Text: "answer"}}
	}}
	e := NewEngine(p, registerRecallTestTools(t, nil))
	e.SetToolSurfacePlanner(recallTestPlanner{})
	b := &recallTestBinding{id: "chat", current: true}
	runRecallTest(t, e, b.context(t), core.Request{
		SessionID:           b.id,
		Messages:            []core.Message{core.UserText("hello")},
		Tools:               []core.ToolSpec{{Name: core.SessionReadToolName}},
		EnableToolDiscovery: true,
	})
	assertRecallRequest(t, p.calls[0], []string{"scoped current"}, 0)
}

func TestRecallInlineBridgeUsesRunContext(t *testing.T) {
	b := &recallTestBinding{id: "chat", current: true}
	registry := registerRecallTestTools(t, func(ctx context.Context) (core.ToolOutput, error) {
		if core.RecallOutputLimit(ctx) != 128 || core.SessionIDFromContext(ctx) != b.id || ctx.Value(recallTestBindingKey{}) != b {
			return core.ToolOutput{}, errors.New("no recall binding or wrong budget")
		}
		if transcript := core.ApprovalTranscriptFromContext(ctx); len(transcript) == 0 || recallCueCount(transcript) != 0 {
			return core.ToolOutput{}, errors.New("bad approval transcript")
		}
		return core.TextOutput(`{"items":[]}`), nil
	})
	allowed := make(chan core.ToolExecutionResponse, 1)
	unrequested := make(chan core.ToolExecutionResponse, 1)
	programmatic := make(chan core.ToolExecutionResponse, 1)
	p := &fakeProvider{
		hasCapabilities: true,
		capabilities:    core.Capabilities{ToolCalls: true, InlineToolLoop: true},
		script: func(_ int, _ core.Request) []core.Event {
			return []core.Event{
				{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "visible", Name: core.SessionReadToolName}, ToolResponse: allowed},
				{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "hidden", Name: core.SessionSearchToolName}, ToolResponse: unrequested},
				{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "programmatic", Name: core.SessionReadToolName, Caller: "programmatic"}, ToolResponse: programmatic},
				{Type: core.EventTextDelta, Text: "answer"},
			}
		},
	}
	e := NewEngine(p, registry)
	e.SetMaxToolOutputChars(128)
	options := core.ResponsesOptions{ProgrammaticToolCalling: core.ProgrammaticToolCallingOptions{Enabled: true, Tools: []string{core.SessionReadToolName}}}
	runRecallTest(t, e, b.context(t), core.Request{
		SessionID: b.id,
		Messages:  []core.Message{core.UserText("hello")},
		Tools:     []core.ToolSpec{{Name: core.SessionReadToolName}},
		Responses: &options,
	})
	if got := p.calls[0].Responses.ProgrammaticToolCalling; got.Enabled || len(got.Tools) != 0 || !options.ProgrammaticToolCalling.Enabled {
		t.Errorf("provider programmatic eligibility = %+v, original = %+v", got, options.ProgrammaticToolCalling)
	}
	select {
	case got := <-allowed:
		if got.Err != nil || got.Result.Content != `{"items":[]}` {
			t.Errorf("allowed bridge result = %+v", got)
		}
	default:
		t.Fatal("missing visible tool response")
	}
	for _, denied := range []chan core.ToolExecutionResponse{unrequested, programmatic} {
		select {
		case got := <-denied:
			if got.Err == nil {
				t.Error("unrequested or programmatic recall ran through the bridge")
			}
		default:
			t.Fatal("missing denied tool response")
		}
	}
	assertRecallRequest(t, p.calls[0], []string{"scoped current"}, 0)
	cell := admitTestCell(t, e)
	for _, name := range []string{core.SessionReadToolName, core.SessionSearchToolName} {
		if slices.Contains(cell.Names(), name) {
			t.Errorf("script catalogue exposes %s", name)
		}
	}
}

func TestRecallPendingResumeRechecksVisibilityAndScope(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		wasOffered, nowScoped bool
	}{
		{name: "offered and still scoped", wasOffered: true, nowScoped: true},
		{name: "not offered before suspension", nowScoped: true},
		{name: "revoked while suspended", wasOffered: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &recallTestBinding{id: "chat", current: tt.wasOffered}
			var executed int
			registry := registerRecallTestTools(t, func(ctx context.Context) (core.ToolOutput, error) {
				executed++
				if limit := core.RecallOutputLimit(ctx); limit != 0 {
					t.Errorf("unexpected output limit %d", limit)
				}
				return core.TextOutput(`{"items":[]}`), nil
			})
			p := &fakeProvider{script: func(int, core.Request) []core.Event {
				return []core.Event{{Type: core.EventTextDelta, Text: "answer"}}
			}}
			e := NewEngine(p, registry)
			call := core.ToolCall{ID: "parked", Name: core.SessionReadToolName}
			req := core.Request{SessionID: b.id, Tools: registry.AllSpecs(), Messages: []core.Message{core.UserText("hello"), buildAssistantMessage("", []core.ToolCall{call}, "")}}
			ctx := core.ContextWithSessionID(b.context(t), b.id)
			ctx = scopeRecallRun(ctx, req, p.Capabilities())
			e.prepareRunProviderRequest(ctx, req, recallRunFrom(ctx), false)
			var suspended *SuspendedError
			if err := e.suspend(ctx, req, 0, []core.ToolCall{call}, false, 1); !errors.As(err, &suspended) {
				t.Fatal(err)
			}
			b.current = tt.nowScoped
			runRecallTest(t, e, ctx, core.Request{Resume: suspended.Continuation})
			if (executed == 1) != (tt.wasOffered && tt.nowScoped) {
				t.Errorf("parked recall executed %d times", executed)
			}
			if tt.nowScoped {
				assertRecallRequest(t, p.calls[0], []string{"scoped current", "scoped current"}, 1)
			} else {
				assertRecallRequest(t, p.calls[0], nil, 0)
			}
		})
	}
}

func assertRecallPrefix(t *testing.T, prior, brief core.Request) {
	t.Helper()
	if !reflect.DeepEqual(prior.Tools, brief.Tools) || len(brief.Messages) <= len(prior.Messages) || !reflect.DeepEqual(prior.Messages, brief.Messages[:len(prior.Messages)]) {
		t.Fatal("brief did not preserve the scoped tool and conversation prefix")
	}
}

func TestManualBriefReusesOnlyProjectedRecall(t *testing.T) {
	for _, current := range []bool{false, true} {
		b := &recallTestBinding{id: "chat", current: current}
		p := &fakeProvider{script: func(int, core.Request) []core.Event { return []core.Event{{Type: core.EventTextDelta, Text: "brief"}} }}
		reg := registerRecallTestTools(t, nil)
		e := NewEngine(p, reg)
		req := core.Request{SessionID: b.id, Model: "test", Tools: reg.AllSpecs(), Messages: []core.Message{core.UserText("question")}}
		runRecallTest(t, e, b.context(t), req)
		req.Messages = append(req.Messages, core.AssistantText("answer"))
		_, err := e.CompactConversation(t.Context(), req, DefaultCompactionConfig(), func() (*CompactionResult, error) { return nil, errors.New("unexpected fallback") })
		if err != nil || len(p.calls) != 2 {
			t.Fatalf("calls=%d, err=%v", len(p.calls), err)
		}
		assertRecallPrefix(t, p.calls[0], p.calls[1])
	}
}

func TestRecallNamesRejectUnscopedTools(t *testing.T) {
	r := NewToolRegistry()
	for _, name := range []string{core.SessionSearchToolName, core.SessionReadToolName} {
		if err := r.Register(registryTestTool{name: name}); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("registration for %q: %v", name, err)
		}
	}
}
