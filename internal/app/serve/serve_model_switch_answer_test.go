package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/modelswap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

// afterToolRound calls then in place of the target's second answer.
type afterToolRound struct {
	*mockprovider.MockProvider
	then func(ctx context.Context) error
	done bool
}

func (p *afterToolRound) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if len(p.RecordedRequests()) == 1 && !p.done {
		p.done = true
		if err := p.then(ctx); err != nil {
			return nil, err
		}
	}
	return p.MockProvider.Stream(ctx, req)
}

// startToolRoundSwitch starts a switch whose target calls a tool, and runs then
// before it continues with "final answer". With handover, the target first
// refuses the original context.
func startToolRoundSwitch(t *testing.T, f *stoppedSwapFixture, handover bool, then func(ctx context.Context) error) {
	t.Helper()
	tool := &serveRuntimeTestTool{}
	tools := engine.NewToolRegistry()
	tools.Register(tool)
	mock := mockprovider.NewMockProvider("new").AddTurn(mockprovider.MockTurn{
		Text: "looking into it", ToolCalls: []core.ToolCall{pendingTestCall("retry_tool", tool.Spec().Name)},
	}).AddTextResponse("final answer")
	var p core.Provider = &afterToolRound{MockProvider: mock, then: then}
	if handover {
		p = rejectOriginalSwitchHistory{p}
	}
	f.candidate.provider, f.candidate.engine = p, engine.NewEngine(p, tools)
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3}, startResponseRunOptions{uiSession: true})
}

// requireHistory checks that the next turn continues from the stored context.
func requireHistory(t *testing.T, history []core.Message, active []session.Message) {
	t.Helper()
	outline := func(messages []core.Message) (lines []string) {
		for _, msg := range messages {
			row := session.NewMessage("outline", msg, -1)
			lines = append(lines, fmt.Sprintf("%s %d %q", row.Role, len(row.Parts), row.TextContent))
		}
		return lines
	}
	if got, want := outline(history), outline(webHistoryMessages(active)); !slices.Equal(got, want) {
		t.Fatalf("loaded history:\n%s\nstored context:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestModelSwitchCommitsWithFirstStoredAnswer(t *testing.T) {
	for _, tc := range []struct{ strategy, outcome string }{
		{"naive", "completed"}, {"naive", "failed"}, {"naive", "cancelled"}, {"naive", "lease lost"},
		{"handover", "completed"}, {"handover", "failed"}, {"handover", "cancelled"},
	} {
		t.Run(tc.strategy+" "+tc.outcome, func(t *testing.T) {
			outcome := tc.outcome
			f := newSwapFixture(t, 0, handoverSource)
			entered := make(chan struct{})
			startToolRoundSwitch(t, f, tc.strategy == "handover", func(ctx context.Context) error {
				meta, err := f.store.Get(ctx, f.sessionID)
				must.NoErr(t, err)
				_, markers := storedSwitches(t, f.store, f.sessionID)
				live := recoveredSwitches(f.run)
				if meta.ProviderKey != "new" || meta.Model != "new-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || len(live) != 1 || live[0].Status != core.ModelSwapSucceeded {
					t.Errorf("after the first tool round: session=%s/%s stored=%+v live=%+v", meta.ProviderKey, meta.Model, markers, live)
				}
				switch outcome {
				case "failed": // a naive attempt would fall back to a handover on this error
					return errors.New("400 invalid_request: messages contain incompatible reasoning")
				case "cancelled", "lease lost":
					close(entered)
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			})
			switch outcome {
			case "cancelled":
				awaitSwitchSignal(t, entered, "second target call")
				f.stop(t)
			case "lease lost":
				awaitSwitchSignal(t, entered, "second target call")
				expireSwitchLease(t, f)
				f.run.cancelRun()
				f.waitSettled(t)
			default:
				f.waitSettled(t)
			}
			if status := f.run.snapshot()["status"]; outcome != "lease lost" && status != outcome {
				t.Fatalf("run status = %v, want %s", status, outcome)
			}
			if active, ok := f.manager.Get(f.sessionID); !ok || active != f.candidate || f.candidate.swapCandidate.Load() {
				t.Fatal("the target runtime did not keep the session")
			}
			meta, err := f.store.Get(t.Context(), f.sessionID)
			must.NoErr(t, err)
			rows, markers := storedSwitches(t, f.store, f.sessionID)
			if meta.Model != "new-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || markers[0].Strategy != tc.strategy || session.HasCompactionBoundary(meta) != (tc.strategy == "handover") || visibleSwitchTextCount(rows, "looking into it") != 1 || retryToolResults(rows) != 1 {
				t.Fatalf("committed switch was undone: model=%q markers=%+v rows=%+v", meta.Model, markers, rows)
			}
			if len(f.source.RecordedRequests()) != 0 {
				t.Fatal("a committed switch went back to the previous model")
			}
			active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
			must.NoErr(t, err)
			requireHistory(t, f.candidate.history, active)
			if outcome != "failed" {
				return
			}
			code, response := doResponsesFirstParty(t, f.srv, fmt.Sprintf(`{"input":"follow up","client_message_id":"follow-up","previous_response_id":%q}`, f.run.snapshot()["continuation_response_id"]))
			if code != 200 || responseOutputText(t, response) != "final answer" {
				t.Fatalf("follow-up on the target = %d %+v", code, response)
			}
		})
	}
}

// A commit that fails leaves the switch undecided, for the next stored answer.
func TestModelSwitchRetriesCommitWithNextAnswer(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	db := openSwitchTestDB(t, f.store)
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER reject_target_session BEFORE UPDATE OF provider_key ON sessions WHEN NEW.provider_key='new' BEGIN SELECT RAISE(ABORT,'injected model commit failure'); END`)))
	startToolRoundSwitch(t, f, false, func(ctx context.Context) error {
		meta, err := f.store.Get(ctx, f.sessionID)
		must.NoErr(t, err)
		if _, markers := storedSwitches(t, f.store, f.sessionID); meta.Model != "old-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapStarted || !f.candidate.swapCandidate.Load() {
			t.Errorf("after the refused commit: model=%q markers=%+v", meta.Model, markers)
		}
		return must.ErrOf(db.Exec(`DROP TRIGGER reject_target_session`))
	})
	f.waitSettled(t)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if _, markers := storedSwitches(t, f.store, f.sessionID); f.run.snapshot()["status"] != "completed" || meta.Model != "new-model" || len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded {
		t.Fatalf("retried commit: run=%v model=%q markers=%+v", f.run.snapshot(), meta.Model, markers)
	}
}

// Context that the target shortened before answering is stored with its first
// answer, and what it shortens later is stored at once.
func TestModelSwitchStoresCompactionsDuringTurn(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "new", Model: "new-model", InputLimit: 1000}})
	t.Cleanup(func() { llm.RegisterConfigLimits(nil) })
	f := newSwapFixture(t, 0, handoverSource)
	for _, msg := range []core.Message{core.UserText(strings.Repeat("long old context ", 1200)), core.AssistantText("historical answer")} {
		must.NoErr(t, f.store.AddMessage(t.Context(), f.sessionID, session.NewMessage(f.sessionID, msg, -1)))
	}
	tool := &serveRuntimeTestTool{}
	tools := engine.NewToolRegistry()
	tools.Register(tool)
	mock := mockprovider.NewMockProvider("new").
		AddTextResponse("summary one").
		AddTurn(mockprovider.MockTurn{Text: "looking into it", ToolCalls: []core.ToolCall{pendingTestCall("retry_tool", tool.Spec().Name)}, Usage: core.Usage{InputTokens: 990, OutputTokens: 5}}).
		AddTextResponse("summary two").
		AddTextResponse("final answer")
	f.candidate.provider, f.candidate.engine, f.candidate.autoCompact = mock, engine.NewEngine(mock, tools), true
	startSwitchTurn(t, f, []core.Message{core.UserText("switch and start")}, core.Request{Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3}, startResponseRunOptions{uiSession: true})
	f.waitSettled(t)
	if status := f.run.snapshot()["status"]; status != "completed" {
		t.Fatalf("run = %+v", f.run.snapshot())
	}
	var boundaries []string
	f.run.mu.Lock()
	for _, event := range f.run.events {
		if event.Event == "response.compaction" {
			var payload struct {
				Seq *int `json:"compaction_seq"`
			}
			must.NoErr(t, json.Unmarshal(event.Data, &payload))
			if payload.Seq == nil {
				boundaries = append(boundaries, "staged")
			} else {
				boundaries = append(boundaries, fmt.Sprint(*payload.Seq))
			}
		}
	}
	f.run.mu.Unlock()
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	active, err := session.LoadActiveMessages(t.Context(), f.store, meta)
	must.NoErr(t, err)
	if want := []string{"staged", fmt.Sprint(meta.CompactionSeq)}; meta.CompactionCount != 2 || !slices.Equal(boundaries, want) {
		t.Fatalf("compaction events = %v with %d stored compactions, want %v", boundaries, meta.CompactionCount, want)
	}
	if sessionMessagesContainText(active, "original question") || visibleSwitchTextCount(active, "final answer") != 1 || !sessionMessagesContainText(active, "summary two") {
		t.Fatalf("active context after both compactions = %+v", active)
	}
	rows, markers := storedSwitches(t, f.store, f.sessionID)
	if len(markers) != 1 || markers[0].Status != core.ModelSwapSucceeded || retryToolResults(rows) != 1 || visibleSwitchTextCount(rows, "looking into it") != 1 || !sessionMessagesContainText(rows, "summary one") {
		t.Fatalf("transcript after both compactions: markers=%+v rows=%+v", markers, rows)
	}
	requireHistory(t, f.candidate.history, active)
}

// Reasoning alone leaves the switch open: the next error still falls back.
func TestReasoningDoesNotCommitModelSwitch(t *testing.T) {
	for _, parts := range []struct {
		name    string
		message core.Message
		want    bool
	}{
		{"reasoning", core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, ReasoningContent: "thinking"}}}, false},
		{"replay", core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartProviderReplay}}}, false},
		{"blank", core.AssistantText("\n"), false},
		{"text", core.AssistantText("hello"), true},
		{"tool call", core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall}}}, true},
	} {
		t.Run(parts.name, func(t *testing.T) {
			f := newSwapFixture(t, 0, handoverSource)
			sw := modelswap.NewSwitch(f.sessionID, core.ModelSwapMarker{ToModel: "new-model", Status: core.ModelSwapStarted})
			commits := 0
			sw.CommitOnAnswer(func(context.Context) (bool, error) { commits++; return true, nil })
			ctx := modelswap.WithSwitch(t.Context(), sw)
			p := newServeRunPersistence(f.candidate, f.sessionID, 1, serveRunSpec{persisted: true}, nil, nil, false, "")
			p.initialPersisted = true
			must.NoErr(t, p.recordModelSwitch(ctx, sw, nil))
			must.NoErr(t, p.responseCompleted(ctx, 0, parts.message, core.TurnMetrics{}))
			must.NoErr(t, p.responseCompleted(ctx, 0, parts.message, core.TurnMetrics{}))
			if sw.Committed() != parts.want || (commits == 1) != parts.want {
				t.Fatalf("committed = %t after %d commits, want %t", sw.Committed(), commits, parts.want)
			}
		})
	}
}

// moveOnSwitchStore moves the session to another worktree just before the write
// that puts a switch into effect.
type moveOnSwitchStore struct {
	*session.SQLiteStore
	dir string
}

func (s moveOnSwitchStore) AddMessageWithTranscriptRev(ctx context.Context, id string, row *session.Message) (int64, error) {
	meta, err := s.Get(ctx, id)
	if err != nil {
		return 0, err
	}
	meta.CWD, meta.WorktreeDir = s.dir, s.dir
	if err := s.Update(ctx, meta); err != nil {
		return 0, err
	}
	return s.SQLiteStore.AddMessageWithTranscriptRev(ctx, id, row)
}

// Tools may be using the workspace when the switch commits, or change it.
func TestModelSwitchCommitLeavesWorkspaceAlone(t *testing.T) {
	f := newSwapFixture(t, 0, handoverSource)
	meta, err := f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	worktree, moved := t.TempDir(), t.TempDir()
	meta.CWD, meta.WorktreeDir = worktree, worktree
	must.NoErr(t, f.store.Update(t.Context(), meta))
	f.candidate.toolMgr, err = tools.NewToolManager(&tools.ToolConfig{}, &config.Config{})
	must.NoErr(t, err)
	plan := responseModelSwapPlan{enabled: true, requestedProvider: "new", requestedModel: "new-model"}
	plan.record = modelswap.NewSwitch(f.sessionID, core.ModelSwapMarker{ToModel: "new-model", Status: core.ModelSwapStarted})
	f.srv.store = moveOnSwitchStore{f.store, moved}
	must.NoErr(t, f.candidate.toolMgr.SetBaseDir(moved))
	before := f.candidate.toolMgr.BaseDir()
	plan.record.MarkRecorded(true)
	plan.record.CommitOnAnswer(func(ctx context.Context) (bool, error) {
		return f.srv.commitAnsweredSwitch(ctx, f.sessionID, plan, f.candidate)
	})
	_, _, err = plan.record.CommitAnswer(t.Context())
	must.NoErr(t, err)
	meta, err = f.store.Get(t.Context(), f.sessionID)
	must.NoErr(t, err)
	if got := f.candidate.toolMgr.BaseDir(); got != before || meta.Model != "new-model" || meta.WorktreeDir != moved {
		t.Fatalf("base dir %q → %q, session model %q in %q", before, got, meta.Model, meta.WorktreeDir)
	}
}
