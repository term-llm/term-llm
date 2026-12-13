package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/restart"
)

type stopGateFunc func(context.Context, StopReview) (bool, string)

func (f stopGateFunc) ReviewStop(ctx context.Context, r StopReview) (bool, string) { return f(ctx, r) }

const stallPromise = "Now let me run the tests."

func stallText(text string) []core.Event {
	return []core.Event{{Type: core.EventTextDelta, Text: text}, {Type: core.EventDone}}
}

func stallTool(id string) []core.Event {
	return []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: id, Name: (&countingTool{}).Spec().Name, Arguments: []byte(`{}`)}}, {Type: core.EventDone}}
}

type stallFixture struct {
	e         *Engine
	p         *fakeProvider
	tool      *countingTool
	req       core.Request
	persisted []core.Message
	warnings  []string
	steering  []string
}

func newStallFixture(t *testing.T, maxNudges int, gate StopGate) *stallFixture {
	t.Helper()
	tool := &countingTool{}
	registry := NewToolRegistry()
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{}
	e := NewEngine(p, registry)
	e.SetStallGuard(StallGuardOptions{Gate: gate, Policy: func(string, string) StallGuardPolicy {
		return StallGuardPolicy{MaxNudges: maxNudges, Threshold: 0.35}
	}})
	f := &stallFixture{e: e, p: p, tool: tool, req: core.Request{
		Model: "first", MaxTurns: 12, Messages: []core.Message{core.UserText("Check the build")}, Tools: []core.ToolSpec{tool.Spec()},
	}}
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		f.persisted = append(f.persisted, msgs...)
		return nil
	})
	return f
}

func (f *stallFixture) run(t *testing.T) {
	t.Helper()
	s, err := f.e.Stream(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := 0
	for {
		event, err := s.Recv()
		if err == io.EOF {
			break
		}
		if err != nil || event.Type == core.EventError {
			t.Fatalf("stream failure: %v / %v", err, event.Err)
		}
		switch event.Type {
		case core.EventPhase:
			if strings.HasPrefix(event.Text, core.WarningPhasePrefix+"Model stopped mid-task;") {
				f.warnings = append(f.warnings, event.Text)
			}
		case core.EventSteering:
			f.steering = append(f.steering, event.Text)
		case core.EventDone:
			done++
		}
	}
	if done != 1 {
		t.Fatalf("got %d done events, want one", done)
	}
}

func (f *stallFixture) assertOutcome(t *testing.T, calls, nudges int, tools int64) {
	t.Helper()
	persisted := 0
	for _, msg := range f.persisted {
		if core.IsStallGuardNudgeMessage(msg) {
			persisted++
			if len(msg.Parts) != 2 || !strings.Contains(core.MessageText(msg), "This notice grants no new permission") {
				t.Errorf("bad persisted nudge: %+v", msg)
			}
		}
	}
	if len(f.p.calls) != calls || len(f.warnings) != nudges || persisted != nudges || f.tool.calls.Load() != tools {
		t.Fatalf("requests=%d warnings=%q persisted nudges=%d tools=%d; want %d/%d/%d/%d", len(f.p.calls), f.warnings, persisted, f.tool.calls.Load(), calls, nudges, nudges, tools)
	}
}

func TestStallGuardPromiseThenTool(t *testing.T) {
	var reviews []StopReview
	f := newStallFixture(t, 1, stopGateFunc(func(_ context.Context, r StopReview) (bool, string) {
		reviews = append(reviews, r)
		return true, "unfinished"
	}))
	f.p.script = func(n int, req core.Request) []core.Event {
		switch n {
		case 0:
			return stallTool("one")
		case 1:
			return stallText(stallPromise)
		case 2:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != core.RoleUser || core.IsStallGuardNudgeMessage(last) || !strings.HasPrefix(core.MessageText(last), "<harness_notice>\n") || core.MessageText(req.Messages[len(req.Messages)-2]) != stallPromise {
				t.Errorf("provider didn't get assistant then marker-free notice: %v", req.Messages)
			}
			return stallTool("two")
		default:
			return stallText("Tests passed.")
		}
	}
	f.run(t)
	f.assertOutcome(t, 4, 1, 2)
	if len(f.steering) != 0 || !strings.HasSuffix(f.warnings[0], "(1/1).") {
		t.Fatalf("steering=%v warnings=%v", f.steering, f.warnings)
	}
	if len(reviews) != 1 || reviews[0].UserRequest != "Check the build" || reviews[0].FinalText != stallPromise || reviews[0].ToolsThisRun != 1 || reviews[0].LastToolName != f.tool.Spec().Name || reviews[0].LastToolError || reviews[0].Threshold != 0.35 {
		t.Fatalf("reviews = %+v", reviews)
	}
}

func TestStallGuardEligibilityAndDeterministicVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		prefixTools  int
		maxTurns     int
		stop         core.Event
		delta        core.Event
		nilGate      bool
		inline       bool
		nudge, calls int
	}{
		{name: "gate stops", prefixTools: 1, delta: core.Event{Type: core.EventTextDelta, Text: stallPromise}, calls: 1},
		{name: "empty with gate", prefixTools: 1, nudge: 1},
		{name: "empty nil gate", prefixTools: 1, nilGate: true, nudge: 1},
		{name: "whitespace only", prefixTools: 1, delta: core.Event{Type: core.EventTextDelta, Text: "  \n"}, nudge: 1},
		{name: "reasoning without replay", prefixTools: 1, delta: core.Event{Type: core.EventReasoningDelta, Text: "thinking"}, nudge: 1},
		{name: "empty explicit final", prefixTools: 1, stop: core.Event{HasFinalAnswer: true}},
		{name: "question", prefixTools: 1, delta: core.Event{Type: core.EventTextDelta, Text: "Should I run the migration?"}},
		{name: "question with options", prefixTools: 1, delta: core.Event{Type: core.EventTextDelta, Text: "Which mode should I use?\n\n1. Fast\n2. Slow\n"}},
		{name: "first reply", delta: core.Event{Type: core.EventTextDelta, Text: stallPromise}},
		{name: "first reply empty"},
		{name: "penultimate turn", prefixTools: 1, maxTurns: 3, delta: core.Event{Type: core.EventTextDelta, Text: stallPromise}},
		{name: "last turn", prefixTools: 2, maxTurns: 3, delta: core.Event{Type: core.EventTextDelta, Text: stallPromise}},
		{name: "inline loop", prefixTools: 1, inline: true, delta: core.Event{Type: core.EventTextDelta, Text: stallPromise}},
		{name: "output length", prefixTools: 1, stop: core.Event{TerminationReason: "length"}},
		{name: "gemini token limit", prefixTools: 1, stop: core.Event{TerminationReason: "MAX_TOKENS"}},
		{name: "native refusal", prefixTools: 1, stop: core.Event{TerminationReason: "refusal"}},
		{name: "content filter", prefixTools: 1, stop: core.Event{TerminationReason: "content-filter"}},
		{name: "terminal failure", prefixTools: 1, stop: core.Event{TerminationReason: "response.failed"}},
		{name: "unknown terminal", prefixTools: 1, stop: core.Event{TerminationReason: "vendor-custom"}, nudge: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviews := 0
			var gate StopGate
			if !tc.nilGate {
				gate = stopGateFunc(func(context.Context, StopReview) (bool, string) { reviews++; return false, "accepted" })
			}
			f := newStallFixture(t, 1, gate)
			if tc.maxTurns > 0 {
				f.req.MaxTurns = tc.maxTurns
			}
			if tc.inline {
				f.p.hasCapabilities = true
				f.p.capabilities = core.Capabilities{ToolCalls: true, InlineToolLoop: true}
			}
			f.p.script = func(n int, req core.Request) []core.Event {
				if n < tc.prefixTools {
					return stallTool(fmt.Sprint(n))
				}
				if n == tc.prefixTools {
					done := tc.stop
					done.Type = core.EventDone
					if tc.delta.Type != "" {
						return []core.Event{tc.delta, done}
					}
					return []core.Event{done}
				}
				if !strings.Contains(core.MessageText(req.Messages[len(req.Messages)-1]), "Your last turn was empty.") {
					t.Error("empty-turn nudge variant not sent")
				}
				return stallText("Finished.")
			}
			f.run(t)
			f.assertOutcome(t, tc.prefixTools+1+tc.nudge, tc.nudge, int64(tc.prefixTools))
			if reviews != tc.calls || len(f.steering) != 0 {
				t.Fatalf("reviews=%d want=%d; steering=%v", reviews, tc.calls, f.steering)
			}
			if _, status := f.e.QueueSteeringWithStatus(QueuedSteering{Message: core.UserText("after stop")}); status != SteeringQueueRunFinished {
				t.Errorf("steering status after stop = %v", status)
			}
		})
	}
}

func TestStallGuardBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		turns         []string
		nudges, tools int
	}{
		{"second consecutive stop accepted", []string{"tool", "stop", "stop"}, 1, 1},
		{"second nudge requires tool and third is blocked", []string{"tool", "stop", "tool", "stop", "tool", "stop"}, 2, 3},
		{"replay probe does not rearm", []string{"tool", "stop", "replay", "stop"}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reviews int
			f := newStallFixture(t, 2, stopGateFunc(func(context.Context, StopReview) (bool, string) { reviews++; return true, "unfinished" }))
			f.p.script = func(n int, _ core.Request) []core.Event {
				switch {
				case n >= len(tc.turns):
					t.Error("unexpected extra turn")
					return []core.Event{{Type: core.EventDone, HasFinalAnswer: true}}
				case tc.turns[n] == "tool":
					return stallTool(fmt.Sprint(n))
				case tc.turns[n] == "replay":
					return []core.Event{{Type: core.EventProviderReplay, ProviderReplay: &core.ProviderReplayItem{Raw: []byte(`{"type":"reasoning","id":"probe"}`)}}, {Type: core.EventDone}}
				default:
					return stallText(stallPromise)
				}
			}
			f.run(t)
			f.assertOutcome(t, len(tc.turns), tc.nudges, int64(tc.tools))
			if reviews != tc.nudges {
				t.Errorf("reviews = %d, want %d", reviews, tc.nudges)
			}
		})
	}
}

func TestStallGuardSteeringBoundary(t *testing.T) {
	for _, when := range []string{"before review", "during review", "after nudge"} {
		t.Run(when, func(t *testing.T) {
			f := newStallFixture(t, 2, nil)
			reviews := 0
			options := f.e.StallGuard()
			options.Gate = stopGateFunc(func(_ context.Context, review StopReview) (bool, string) {
				reviews++
				if when == "during review" && reviews == 1 {
					f.e.Steer("human clarification")
				}
				return true, "unfinished"
			})
			f.e.SetStallGuard(options)
			f.p.script = func(n int, req core.Request) []core.Event {
				switch n {
				case 0:
					return stallTool("one")
				case 1:
					if when == "before review" {
						f.e.Steer("human clarification")
					}
					return stallText(stallPromise)
				case 2:
					if when == "after nudge" {
						f.e.Steer("human clarification")
						return stallText(stallPromise)
					}
				}
				if got := core.MessageText(req.Messages[len(req.Messages)-1]); got != "human clarification" {
					t.Errorf("steering didn't win: %q", got)
				}
				// Still tools in the run, but no tool since the human steer.
				return stallText("Now let me follow the clarification.")
			}
			f.run(t)
			nudge, review := 0, 0
			if when != "before review" {
				review++
			}
			if when == "after nudge" {
				nudge++
			}
			f.assertOutcome(t, 3+nudge, nudge, 1)
			if reviews != review || !slices.Equal(f.steering, []string{"human clarification"}) {
				t.Errorf("reviews = %d (want %d), steers = %v", reviews, review, f.steering)
			}
		})
	}
}

func TestStallGuardStoppingModelPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstMax  int
		secondMax int
		switchAt  int
		models    []string
		nudges    int
		tools     int64
	}{
		{"guarded to unguarded before stop", 1, 0, 0, []string{"first", "second"}, 0, 1},
		{"unguarded to guarded before stop", 0, 1, 0, []string{"first", "second", "second"}, 1, 1},
		{"switch queued by stopping turn", 1, 0, 1, []string{"first", "first", "second"}, 1, 1},
		{"new model lower budget remains spent", 2, 1, 1, []string{"first", "first", "second", "second"}, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStallFixture(t, 0, nil)
			var thresholds []float64
			f.e.SetStallGuard(StallGuardOptions{Policy: func(provider, model string) StallGuardPolicy {
				if provider != "fake" {
					t.Errorf("policy provider = %q", provider)
				}
				if model == "first" {
					return StallGuardPolicy{MaxNudges: tc.firstMax, Threshold: 0.25}
				}
				return StallGuardPolicy{MaxNudges: tc.secondMax, Threshold: 0.75}
			}, Gate: stopGateFunc(func(_ context.Context, r StopReview) (bool, string) {
				thresholds = append(thresholds, r.Threshold)
				return true, "unfinished"
			})})
			f.p.script = func(n int, req core.Request) []core.Event {
				if n >= len(tc.models) || req.Model != tc.models[n] {
					t.Errorf("call %d model = %s, sequence wanted %v", n, req.Model, tc.models)
					return []core.Event{{Type: core.EventDone, HasFinalAnswer: true}}
				}
				if n == tc.switchAt {
					f.e.QueueRequestModelSwitch("second")
				}
				if n == 0 || (n == 2 && tc.tools == 2) {
					return stallTool(fmt.Sprint(n))
				}
				return stallText(stallPromise)
			}
			f.run(t)
			f.assertOutcome(t, len(tc.models), tc.nudges, tc.tools)
			var want []float64
			if tc.nudges > 0 {
				want = []float64{0.25}
				if tc.switchAt == 0 {
					want = []float64{0.75}
				}
			}
			if !slices.Equal(thresholds, want) {
				t.Fatalf("thresholds = %v, want %v", thresholds, want)
			}
		})
	}
}

func TestStallGuardCompactionKeepsUserRequest(t *testing.T) {
	var reviews []StopReview
	f := newStallFixture(t, 1, stopGateFunc(func(_ context.Context, r StopReview) (bool, string) {
		reviews = append(reviews, r)
		return true, "unfinished"
	}))
	compaction := DefaultCompactionConfig()
	compaction.SoftThresholdRatio = 0.5
	compaction.RecentRawTokenBudget = -1
	f.e.SetCompaction(1000, compaction)
	f.req.Messages = append([]core.Message{core.SystemText("system"), core.UserText(strings.Repeat("soft threshold history ", 120)), core.AssistantText("prior answer")}, f.req.Messages...)
	f.p.script = func(n int, req core.Request) []core.Event {
		switch n {
		case 0:
			if got := core.MessageText(req.Messages[len(req.Messages)-1]); !strings.Contains(got, ContextContinuationBriefPrompt) {
				t.Errorf("missing compaction brief: %q", got)
			}
			return stallText("checkpoint: the task is to check the build")
		case 1:
			if got := core.MessageText(req.Messages[len(req.Messages)-1]); got != ContextContinuationPrompt {
				t.Errorf("missing compaction continuation: %q", got)
			}
			return stallTool("after-compaction")
		default:
			return stallText(stallPromise)
		}
	}
	f.run(t)
	f.assertOutcome(t, 4, 1, 1)
	if len(reviews) != 1 || reviews[0].UserRequest != "Check the build" {
		t.Fatalf("reviews after compaction = %+v", reviews)
	}
}

func TestTrailingProseQuestion(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Run `tool --help?`, view https://site.invalid/?q=query, then test.\n~~~go\nfmt.Println(\"?\")\n~~~", false},
		{"I will test.\n```sh\necho '?'", false},
		{"Which option?\n```text\n" + strings.Repeat("ignored", 150) + "\n```\n- one\n- two", true},
		{"An old question? " + strings.Repeat("α", 601), false},
		{"继续吗？", true},
		{"Should I open https://example.invalid/page?", true},
	} {
		if got := trailingProseQuestion(tc.text); got != tc.want {
			t.Errorf("trailingProseQuestion(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestStallGuardNudgeExcludedFromApprovalTranscript(t *testing.T) {
	msgs := []core.Message{core.UserText("run unit tests"), core.StallGuardNudgeText("automated notice")}
	got := buildApprovalTranscript(msgs, msgs, core.AssistantText("running tests"))
	if len(got) != 3 || core.MessageText(got[0]) != "run unit tests" || core.MessageText(got[1]) != "run unit tests" {
		t.Fatalf("approval transcript = %+v", got)
	}
}

// A rejected call still yields a tool result, and a stop right after it is
// the stall the guard exists for, so it re-arms the guard.
func TestStallGuardRejectedToolRearms(t *testing.T) {
	f := newStallFixture(t, 2, stopGateFunc(func(context.Context, StopReview) (bool, string) { return true, "unfinished" }))
	f.p.script = func(n int, _ core.Request) []core.Event {
		switch n {
		case 0:
			return stallTool("first")
		case 2:
			f.e.SetAllowedToolsFilter([]string{})
			return stallTool("denied")
		default:
			return stallText(stallPromise)
		}
	}
	f.run(t)
	f.assertOutcome(t, 5, 2, 1)
}

func TestStallGuardCheckpointSurvivesCompactionAndRestart(t *testing.T) {
	f := newStallFixture(t, 2, nil)
	f.req.Messages = append([]core.Message{core.SystemText("system"), core.UserText(strings.Repeat("soft threshold history ", 120)), core.AssistantText("prior answer")}, f.req.Messages...)
	compaction := DefaultCompactionConfig()
	compaction.SoftThresholdRatio, compaction.RecentRawTokenBudget = 0.5, -1
	f.e.SetCompaction(1000, compaction)
	f.p.script = func(n int, _ core.Request) []core.Event {
		switch n {
		case 0:
			return stallText("checkpoint: current task is to check the build")
		case 1:
			return stallTool("after-compaction")
		case 2:
			return []core.Event{{Type: core.EventDone}}
		default:
			return stallText(stallPromise)
		}
	}
	coordinator := &restart.Coordinator{}
	root, release, err := coordinator.Root(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, closeTask := coordinator.NewTask(root)
	defer closeTask()
	stop, err := coordinator.Bind(t.Context(), func(context.Context) error { return errors.New("fixture exec") })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		for _, msg := range msgs {
			if core.IsStallGuardNudgeMessage(msg) {
				coordinator.Request()
			}
		}
		return nil
	})
	stream, err := f.e.Stream(ctx, f.req)
	if err != nil {
		t.Fatal(err)
	}
	saved := readSuspension(t, stream)
	if saved.Turn != 2 || saved.StallGuard == nil || saved.StallGuard.UserRequest != "Check the build" ||
		saved.StallGuard.ToolsThisRun != 1 || saved.StallGuard.NudgesUsed != 1 || !saved.StallGuard.NudgedSinceLastTool {
		t.Fatalf("bad stall guard checkpoint: turn=%d, state=%+v", saved.Turn, saved.StallGuard)
	}
	// Restoration uses the serialized execution state, not the rewritten history.
	encoded, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var frozen core.Continuation
	if err := json.Unmarshal(encoded, &frozen); err != nil {
		t.Fatal(err)
	}
	resumed := newStallFixture(t, 2, stopGateFunc(func(context.Context, StopReview) (bool, string) {
		t.Error("stop was reviewed again without any intervening tool")
		return true, "unfinished"
	}))
	resumed.req.Resume = &frozen
	resumed.p.script = func(_ int, req core.Request) []core.Event {
		if !strings.Contains(core.MessageText(req.Messages[len(req.Messages)-1]), "Your last turn was empty.") {
			t.Error("resume request lost the nudge")
		}
		return stallText(stallPromise)
	}
	resumed.run(t)
	resumed.assertOutcome(t, 1, 0, 0)
}

func TestStallGuardReviewIncludesOpenPlanSteps(t *testing.T) {
	gate := stopGateFunc(func(_ context.Context, r StopReview) (bool, string) {
		if !slices.Equal(r.OpenPlanSteps, []string{"Run tests", "Review diff"}) {
			t.Errorf("open plan = %v", r.OpenPlanSteps)
		}
		return false, "accepted"
	})
	s := stallGuardRunState{options: StallGuardOptions{Gate: gate}}
	m := []core.Message{
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{
			ID: "plan", Name: "update_plan", Arguments: []byte(`{"plan":[{"step":"Write regression","status":"completed"},{"step":"Run tests","status":"in_progress"},{"step":"Review diff","status":"pending"}]}`),
		}}}},
		core.ToolResultMessage("plan", "update_plan", "success", nil),
	}
	if cont, layer, _ := s.review(t.Context(), m, stallPromise, false, 0.2); cont || layer != 2 {
		t.Fatalf("did not use classifier verdict: %v, layer %d", cont, layer)
	}
}

type configuredStallTestProvider struct{ *fakeProvider }

func (configuredStallTestProvider) ConfiguredProviderKey() string { return "custom-provider" }

func TestStallGuardPolicyUsesConfiguredProviderKey(t *testing.T) {
	f := newStallFixture(t, 1, nil)
	f.e.provider = configuredStallTestProvider{f.p}
	f.e.SetStallGuard(StallGuardOptions{Policy: func(provider, model string) StallGuardPolicy {
		if provider == "custom-provider" && model == "first" {
			return StallGuardPolicy{MaxNudges: 1}
		}
		return StallGuardPolicy{}
	}})
	f.p.script = func(n int, _ core.Request) []core.Event {
		if n == 0 {
			return stallTool("one")
		}
		return []core.Event{{Type: core.EventDone}}
	}
	f.run(t)
	f.assertOutcome(t, 3, 1, 1)
}

func TestStallGuardShadow(t *testing.T) {
	for _, tc := range []struct {
		name, text           string
		classify, wouldNudge bool
	}{
		{"empty", "", false, true},
		{"promise", stallPromise, true, true},
		{"accepted", "Done.", true, false},
		{"question", "Do you agree?", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			var reviews int
			f := newStallFixture(t, 1, stopGateFunc(func(context.Context, StopReview) (bool, string) {
				reviews++
				return tc.wouldNudge, "fixture"
			}))
			o := f.e.StallGuard()
			o.Policy = func(string, string) StallGuardPolicy { return StallGuardPolicy{MaxNudges: 1, Shadow: true} }
			f.e.SetStallGuard(o)
			f.p.script = func(n int, _ core.Request) []core.Event {
				if n == 0 {
					return stallTool("one")
				}
				return stallText(tc.text)
			}
			f.run(t)
			f.assertOutcome(t, 2, 0, 1)
			if (reviews == 1) != tc.classify || !strings.Contains(log.String(), fmt.Sprintf("shadow=true would_nudge=%t continue=false", tc.wouldNudge)) || strings.Contains(log.String(), "Check the build") || strings.Contains(log.String(), stallPromise) {
				t.Errorf("reviews=%d log=%q", reviews, log.String())
			}
		})
	}
}

func TestStallGuardPromptEvidence(t *testing.T) {
	const secret = "not for classification"
	want := strings.Repeat("界", core.StallGuardTextCap)
	m := core.Message{Role: core.RoleUser, DisplayText: secret, Parts: []core.Part{
		{Type: core.PartFile, Text: secret},
		{Type: core.PartAgentMention, Text: secret},
		core.UserPromptPart("", secret),
		core.UserPromptPart(want+"omit", secret+want+"omit"),
	}}
	s := newStallGuardRunState(StallGuardOptions{Policy: func(string, string) StallGuardPolicy { return StallGuardPolicy{MaxNudges: 1} }}, []core.Message{m}, 1, nil)
	provider := providerSafeRequestMessages([]core.Message{m})[0]
	if provider.Parts[2].PromptExcerpt != nil || provider.Parts[2].Text != secret || m.Parts[2].PromptExcerpt == nil {
		t.Fatal("provider projection leaked prompt metadata or modified the original message")
	}
	if s.UserRequest != want {
		t.Fatalf("unexpected checkpoint prompt: %q", s.UserRequest)
	}
	s.ToolsSinceUser = 3
	steer := core.UserText("new request")
	steer.Parts = append(steer.Parts, core.Part{Type: core.PartFile, Text: secret}, core.Part{Type: core.PartText, Text: "\n\n--- BEGIN USER-PROVIDED FILE: " + secret})
	s.observeSteering([]queuedSteering{{Message: steer, DisplayText: secret}})
	if s.UserRequest != "new request" || s.ToolsSinceUser != 0 {
		t.Fatalf("steering evidence: %+v", s.StallGuardCheckpoint)
	}
	for _, legacy := range []string{"<<<<< FILE: f >>>>>\n", "<<<<< STDIN >>>>>\n", "<term_llm_agent_mentions>"} {
		if got, human := StallGuardPrompt(core.UserText(legacy + secret)); !human || got != "" {
			t.Errorf("legacy context: %q, human=%v", got, human)
		}
	}
	var old core.StallGuardCheckpoint
	if err := json.Unmarshal([]byte(`{"UserRequest":"old expanded files","ToolsSinceUser":1}`), &old); err != nil || old.UserRequest != "" || old.ToolsSinceUser != 1 {
		t.Fatalf("old checkpoint = %+v, err=%v", old, err)
	}
}
