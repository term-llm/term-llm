package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/restart"
)

type persistentFixture struct {
	*fakeProvider
	localClock bool
	stream     func(context.Context, core.Request) (core.Stream, error)
}

func (p *persistentFixture) PersistentLocalClock() bool { return p.localClock }
func (p *persistentFixture) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if p.stream != nil {
		return p.stream(ctx, req)
	}
	return p.fakeProvider.Stream(ctx, req)
}

func TestPersistentEngineClockAndSteering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		turn := core.NewPersistentTurn()
		started := time.Now().UTC()
		deadline := started.Add(24 * time.Hour)
		p := &persistentFixture{fakeProvider: &fakeProvider{}, localClock: true}
		e := NewEngine(p, nil)
		p.script = func(call int, req core.Request) []core.Event {
			switch call {
			case 0:
				_, status := e.QueueSteeringWithStatus(QueuedSteering{ID: "steer", Message: core.UserText("refine the task")})
				if status != SteeringQueueQueued {
					t.Errorf("steer status = %s", status)
				}
				time.Sleep(5 * time.Second) // synctest virtual clock
				return []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "clock", Name: core.PersistentClockName, Arguments: json.RawMessage(`{}`)}}, {Type: core.EventDone}}
			case 1:
				_, status := e.QueueSteeringWithStatus(QueuedSteering{ID: "late", Message: core.UserText("new request")})
				if status != SteeringQueueQueued {
					t.Errorf("late steer status = %s", status)
				}
				return []core.Event{{Type: core.EventTextDelta, Text: "finished"}, {Type: core.EventDone, HasFinalAnswer: true}}
			default:
				return []core.Event{{Type: core.EventTextDelta, Text: "normal"}, {Type: core.EventDone}}
			}
		}
		req := core.Request{Persistent: turn, Messages: []core.Message{core.UserText("original task")}, MaxTurns: 5, MaxOutputTokens: 123}
		s, err := e.Stream(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		var phase string
		result, err := core.CollectTextStream(s, func(event core.Event) error {
			if event.Type == core.EventPhase {
				phase = event.Text
			}
			return nil
		})
		_ = s.Close()
		if err != nil || result.Text != "finished" || len(p.calls) != 2 {
			t.Fatalf("got %q, %v in %d calls", result.Text, err, len(p.calls))
		}
		if !strings.Contains(phase, deadline.Format(time.RFC3339)) || !strings.Contains(phase, "5 model turns") || !strings.Contains(phase, "123 requested output tokens") {
			t.Fatalf("missing visible run limits: %q", phase)
		}
		next := p.calls[1]
		if next.Persistent != turn || !next.Persistent.Deadline().Equal(deadline) || next.MaxTurns != req.MaxTurns || next.MaxOutputTokens != req.MaxOutputTokens {
			t.Fatalf("run state or budgets changed across tool continuation: %+v", next)
		}
		wantClock := started.Add(5 * time.Second).Format(time.RFC3339Nano)
		if !slices.ContainsFunc(next.Messages, func(msg core.Message) bool {
			return slices.ContainsFunc(msg.Parts, func(part core.Part) bool {
				return part.ToolResult != nil && part.ToolResult.ID == "clock" && part.ToolResult.Content == wantClock
			})
		}) || core.MessageText(next.Messages[len(next.Messages)-1]) != "refine the task" {
			t.Fatalf("clock/steer not replayed: %+v", next.Messages)
		}
		if p.resetCalls != 2 || e.lastTurnRequest != nil || len(e.ListPendingSteering()) != 1 {
			t.Fatalf("persistent state leaked or late steering started a follow-up: resets=%d, cache=%+v pending=%+v", p.resetCalls, e.lastTurnRequest, e.ListPendingSteering())
		}
		if _, err := e.Stream(context.Background(), req); err == nil {
			t.Fatal("a used opt-in restarted")
		}
		if _, ok := e.tools.Get(core.PersistentClockName); ok {
			t.Fatal("clock was registered globally")
		}
		req.Persistent = nil
		normal, err := e.Stream(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		drainStream(t, normal)
		_ = normal.Close()
		if len(p.calls) != 3 || p.calls[2].Persistent != nil {
			t.Fatal("normal follow-up inherited persistent reasoning")
		}
	})
}

func TestPersistentEngineDeadlineAndStop(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "deadline"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, cancelled := make(chan struct{}), make(chan error, 1)
				p := &persistentFixture{fakeProvider: &fakeProvider{}}
				p.stream = func(ctx context.Context, _ core.Request) (core.Stream, error) {
					close(started)
					return corestream.New(ctx, func(ctx context.Context, _ corestream.Sender) error {
						<-ctx.Done()
						cancelled <- context.Cause(ctx)
						return ctx.Err()
					}), nil
				}
				e := NewEngine(p, nil)
				turn := core.NewPersistentTurn()
				s, err := e.Stream(context.Background(), core.Request{Persistent: turn, Messages: []core.Message{core.UserText("wait")}})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				<-started
				if stop {
					_ = s.Close()
					if !errors.Is(<-cancelled, context.Canceled) || !time.Now().Before(turn.Deadline()) {
						t.Fatal("Stop did not cancel the current provider request promptly")
					}
				} else {
					_, err := core.CollectTextStream(s, nil)
					if !errors.Is(err, core.ErrPersistentDeadlineExceeded) || !errors.Is(<-cancelled, core.ErrPersistentDeadlineExceeded) || !time.Now().Equal(turn.Deadline()) {
						t.Fatalf("expiry at %s (wanted %s): %v", time.Now(), turn.Deadline(), err)
					}
				}
			})
		})
	}
}

func TestPersistentEngineDoesNotReplayAnUncertainAction(t *testing.T) {
	for _, failure := range []error{core.ErrPersistentDeadlineExceeded, &corestream.StreamIncompleteError{Transport: "fixture"}} {
		p := &persistentFixture{fakeProvider: &fakeProvider{}}
		count := 0
		p.stream = func(ctx context.Context, _ core.Request) (core.Stream, error) {
			count++
			return &errAfterEventsStream{
				events: []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "once", Name: "effect", Arguments: json.RawMessage(`{}`)}}},
				err:    failure,
			}, nil
		}
		tool := &continuationTool{}
		e := NewEngine(p, nil)
		e.RegisterTool(tool)
		s, err := e.Stream(context.Background(), core.Request{Persistent: core.NewPersistentTurn(), Tools: []core.ToolSpec{tool.Spec()}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = core.CollectTextStream(s, nil)
		_ = s.Close()
		if !errors.Is(err, failure) || count != 1 || tool.calls.Load() != 0 {
			t.Fatalf("uncertain work: err=%v, requests=%d, executions=%d", err, count, tool.calls.Load())
		}
	}
}

func TestPersistentEngineDoesNotCheckpointForRestart(t *testing.T) {
	c := &restart.Coordinator{}
	ctx, release, err := c.Root(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, closeTask := c.NewTask(ctx)
	defer closeTask()
	stop, err := c.Bind(context.Background(), func(context.Context) error { return errors.New("fixture exec") })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	tool := &continuationTool{}
	p := &persistentFixture{fakeProvider: &fakeProvider{script: func(int, core.Request) []core.Event {
		return []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "once", Name: "effect", Arguments: json.RawMessage(`{}`)}}}
	}}}
	e := NewEngine(p, nil)
	e.RegisterTool(tool)
	e.SetResponseCompletedCallback(func(context.Context, int, core.Message, core.TurnMetrics) error { c.Request(); return nil })
	s, err := e.Stream(ctx, core.Request{Persistent: core.NewPersistentTurn(), Tools: []core.ToolSpec{tool.Spec()}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = core.CollectTextStream(s, nil)
	_ = s.Close()
	if !errors.Is(err, core.ErrPersistentRestart) || tool.calls.Load() != 0 {
		t.Fatalf("restart returned %v, executed tool %d times", err, tool.calls.Load())
	}
}

func TestPersistentCompactionRestoresOnlyTheActiveDeadline(t *testing.T) {
	turn, old := core.NewPersistentTurn(), core.NewPersistentTurn()
	deadline := func(owner *core.PersistentTurn) core.Part {
		return core.Part{Type: core.PartProviderReplay, ProviderReplay: &core.ProviderReplayItem{
			Raw: json.RawMessage(`{"type":"reasoning_deadline"}`), PersistentDeadline: true, PersistentTurn: owner,
		}}
	}
	current := deadline(turn)
	retained := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartProviderReplay, ProviderReplay: &core.ProviderReplayItem{Raw: json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque"}`), PersistentTurn: turn}}}}
	summary := core.UserText("summary")
	compacted := []core.Message{summary, retained}
	original := []core.Message{{Role: core.RoleAssistant, Parts: []core.Part{deadline(old), current}}, retained}
	got := restorePersistentDeadline(compacted, original, turn)
	if len(got) != 3 || got[1].Parts[0].ProviderReplay != current.ProviderReplay || got[2].Parts[0].ProviderReplay != retained.Parts[0].ProviderReplay {
		t.Fatalf("active cutoff was not restored before the retained replay: %+v", got)
	}
	if len(restorePersistentDeadline(got, original, turn)) != 3 || len(restorePersistentDeadline(compacted, original, nil)) != 2 {
		t.Fatal("deadline was duplicated or inherited")
	}
}

func TestPersistentReactiveCompactionUsesAnIsolatedBriefAndRestoresRun(t *testing.T) {
	useTestInputLimit(t, "fake", "persistent-test", 50_000)
	turn := core.NewPersistentTurn()
	p := &persistentFixture{fakeProvider: &fakeProvider{}, localClock: true}
	var requests []core.Request
	p.stream = func(ctx context.Context, req core.Request) (core.Stream, error) {
		requests = append(requests, req)
		switch len(requests) {
		case 1:
			return &sliceStream{events: []core.Event{
				{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "clock", Name: core.PersistentClockName, Arguments: json.RawMessage(`{}`)}},
				{Type: core.EventProviderReplay, ProviderReplay: &core.ProviderReplayItem{Raw: json.RawMessage(`{"type":"reasoning_deadline","id":"rd"}`), PersistentTurn: turn, PersistentDeadline: true}},
				{Type: core.EventDone},
			}}, nil
		case 2:
			return nil, errors.New("context length exceeded")
		case 3:
			return &sliceStream{events: []core.Event{{Type: core.EventTextDelta, Text: "brief"}, {Type: core.EventDone}}}, nil
		default:
			return &sliceStream{events: []core.Event{{Type: core.EventTextDelta, Text: "answer after compaction"}, {Type: core.EventDone, HasFinalAnswer: true}}}, nil
		}
	}
	e := NewEngine(p, nil)
	e.ConfigureContextManagement(p, "fake", "persistent-test", true)
	s, err := e.Stream(context.Background(), core.Request{Persistent: turn, Model: "persistent-test", Messages: []core.Message{core.UserText("task")}, MaxTurns: 3})
	if err != nil {
		t.Fatal(err)
	}
	result, err := core.CollectTextStream(s, nil)
	_ = s.Close()
	if err != nil || result.Text != "answer after compaction" || len(requests) != 4 {
		t.Fatalf("compaction resume: %q %v after %d requests", result.Text, err, len(requests))
	}
	if !requests[2].Ephemeral || requests[2].Persistent != nil || len(requests[2].Tools) != 0 {
		t.Fatal("compaction brief inherited persistent mode or tools")
	}
	if final := requests[3]; final.Persistent != turn || final.CacheRoutingID == "" || final.MaxTurns != 3 || !slices.ContainsFunc(final.Messages, func(msg core.Message) bool {
		return slices.ContainsFunc(msg.Parts, func(part core.Part) bool {
			return part.ProviderReplay != nil && part.ProviderReplay.PersistentTurn == turn && part.ProviderReplay.PersistentDeadline
		})
	}) {
		t.Fatalf("compaction did not restore the same deadline and budgets: %+v", final)
	}
}

func TestPersistentStopDoesNotStartStallGuardFollowup(t *testing.T) {
	f := newStallFixture(t, 1, stopGateFunc(func(context.Context, StopReview) (bool, string) {
		t.Error("unexpected automatic stop review")
		return true, "unfinished"
	}))
	f.e.provider = &persistentFixture{fakeProvider: f.p}
	f.req.Persistent = core.NewPersistentTurn()
	f.p.script = func(n int, req core.Request) []core.Event {
		if n == 0 {
			return stallTool("one")
		}
		return stallText(stallPromise)
	}
	f.run(t)
	f.assertOutcome(t, 2, 0, 1)
}
