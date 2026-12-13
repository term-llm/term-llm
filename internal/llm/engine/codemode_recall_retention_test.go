package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// A fake VM isolates retention from the already-tested bridge admission path.
func recallRetentionCell(e *Engine, run *recallRun, id string, tainted bool) (*codeModeAsyncCell, context.Context) {
	s := e.codeModeSessions
	ctx := context.WithValue(asyncCodeContext(run.sessionID, ""), recallRunKey{}, run)
	cellCtx, cancel := context.WithCancel(ctx)
	capability := &nestedCell{engine: e, recall: run, done: make(chan struct{}), images: make(map[string]core.ToolImageData)}
	capability.recallTainted.Store(tainted)
	cell := newCodeModeAsyncCell(s, id, run.sessionID, capability)
	cell.owner = s.ownerLocked(run.sessionID)
	cell.owner.live[id] = cell
	cell.cancel = cancel
	e.sessionWorkLocked(run.sessionID).active++
	return cell, cellCtx
}

func requireExpiredRecall(t *testing.T, result core.CodeModeCallResult, err error) {
	t.Helper()
	if err != nil || result.Status != "failed" || !result.IsError || result.ErrorCode != "recall_expired" || !result.RecallOutput ||
		result.HasMoreOutput || result.StateCommitted || len(result.Parts) != 0 || len(result.Media) != 0 || len(result.Calls) != 0 {
		t.Fatalf("expected only a recall expiry receipt: %+v (%v)", result, err)
	}
}

func TestCodeModeRecallRetentionWaitsStayInOriginatingRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		t.Cleanup(e.CloseCodeMode)
		run := &recallRun{sessionID: "shared"}
		a, ctx := recallRetentionCell(e, run, "cell", false)
		other := context.WithValue(ctx, recallRunKey{}, &recallRun{sessionID: run.sessionID})
		unscoped := asyncCodeContext(run.sessionID, "")
		crossRunResult := make(chan core.CodeModeCallResult, 1)
		go func() {
			result, _ := e.WaitCodeMode(other, a.id, time.Second, 0)
			crossRunResult <- result
		}()
		synctest.Wait() // The foreign observer started while the cell was untainted.
		a.capability.recallTainted.Store(true)
		a.capability.record(core.CodeModeCallOutcome{ID: "recall", Name: core.SessionSearchToolName, Status: "completed", Outcome: "completed"})
		a.emitText("recalled text")
		requireExpiredRecall(t, <-crossRunResult, nil)

		result, err := e.CancelCodeMode(unscoped, a.id)
		requireExpiredRecall(t, result, err)
		if ctx.Err() != nil {
			t.Fatal("foreign cancel stopped the originating run's cell")
		}

		first, err := e.WaitCodeMode(ctx, a.id, 0, 1)
		if err != nil || !first.RecallOutput || !first.HasMoreOutput || partsText(first) != "reca" || len(first.Calls) != 1 {
			t.Fatalf("originating run lost output to foreign observation: %+v (%v)", first, err)
		}
		next, err := e.WaitCodeMode(ctx, a.id, 0, 0)
		if err != nil || !next.RecallOutput || next.HasMoreOutput || partsText(next) != "lled text" || len(next.Calls) != 0 {
			t.Fatalf("paginated output lost its taint: %+v (%v)", next, err)
		}
		yielded, err := e.WaitCodeMode(ctx, a.id, time.Millisecond, 0)
		if err != nil || !yielded.RecallOutput || yielded.Status != "yielded" || ctx.Err() != nil {
			t.Fatalf("observation deadline revoked the cell: %+v (%v)", yielded, err)
		}
		a.emitText("still available")
		next, err = e.WaitCodeMode(ctx, a.id, 0, 0)
		if err != nil || !next.RecallOutput || partsText(next) != "\nstill available" {
			t.Fatalf("originating run could not drain after yielding: %+v (%v)", next, err)
		}
	})
}

func TestCodeModeRecallRetentionExpiresLiveAndTerminalCells(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		t.Cleanup(e.CloseCodeMode)
		run := &recallRun{sessionID: "shared"}
		live, ctx := recallRetentionCell(e, run, "live", true)
		terminal, _ := recallRetentionCell(e, run, "terminal", true)
		ordinary, ordinaryCtx := recallRetentionCell(e, run, "ordinary", false)
		other, otherCtx := recallRetentionCell(e, &recallRun{sessionID: run.sessionID}, "other", true)
		for _, a := range []*codeModeAsyncCell{live, terminal, ordinary, other} {
			a.emitText(a.id + " output")
		}
		terminal.capability.images["image"] = core.ToolImageData{Base64: "YWJj"}
		if err := terminal.emit("image", json.RawMessage(`"image"`)); err != nil {
			t.Fatal(err)
		}
		terminal.finish(codemode.Result{Status: "failed", Error: "secret original VM error"})
		synctest.Wait() // One cell is already in the terminal list.

		live.capability.live = 1 // A native call is still holding its real effect lease.
		live.capability.record(core.CodeModeCallOutcome{ID: "active", Name: "effect", Status: "executing", Outcome: "outcome_unknown", Arguments: json.RawMessage(`{"secret":true}`), Error: "secret", GuardianReviews: []core.GuardianReview{{}}})
		live.capability.record(core.CodeModeCallOutcome{ID: "old", Name: "previous", Status: "completed", Outcome: "completed"})
		live.capability.record(core.CodeModeCallOutcome{ID: "recall", Name: core.SessionReadToolName, Status: "executing", Outcome: "outcome_unknown"})

		e.endRecallRun(run)
		if ctx.Err() == nil || ordinaryCtx.Err() != nil || otherCtx.Err() != nil {
			t.Fatal("expiry must cancel only recall-tainted cells of the ending run")
		}
		if len(live.parts) != 0 || len(terminal.parts) != 0 || live.owner.imageBytes != 0 {
			t.Fatal("expiry did not release queued text and images")
		}
		live.emitText("racing emission")
		if err := live.emit("image", json.RawMessage(`"late-image"`)); err != nil || len(live.parts) != 0 {
			t.Fatalf("late emission was not dropped: %v", err)
		}
		live.capability.record(core.CodeModeCallOutcome{ID: "late", Name: "late", Status: "completed", Outcome: "completed", Arguments: json.RawMessage(`{"secret":true}`)})

		result, err := e.CancelCodeMode(asyncCodeContext(run.sessionID, ""), live.id)
		requireExpiredRecall(t, result, err)
		calls := result.UnsettledCalls
		if len(calls) != 1 || calls[0].ID != "active" || calls[0].Outcome != "outcome_unknown" || len(calls[0].Arguments) != 0 || calls[0].Error != "" || len(calls[0].GuardianReviews) != 0 {
			t.Fatalf("expired receipt did not whitelist only the in-flight effect: %+v", calls)
		}
		live.finish(codemode.Result{Status: "failed", Error: "private late VM error"})
		synctest.Wait()
		foundQuarantined := false
		for _, summary := range e.CodeModeCells(run.sessionID) {
			if summary.CellID == live.id {
				foundQuarantined = summary.Live && summary.Status == "quarantined" && !summary.HasMoreOutput && summary.UnsettledCalls == 1
			}
		}
		if !foundQuarantined || e.codeModeSessions.lookup(live.id, run.sessionID) != live {
			t.Fatal("original cell was released while an actual effect was still in flight")
		}
		live.capability.mu.Lock()
		live.capability.live--
		live.capability.finishLocked()
		live.capability.mu.Unlock()
		synctest.Wait()

		for _, a := range []*codeModeAsyncCell{live, terminal} {
			if receipt := e.codeModeSessions.lookup(a.id, run.sessionID); receipt == a || receipt.capability != nil {
				t.Fatalf("expired receipt retained its original capability: %+v", receipt)
			}
			result, err := e.WaitCodeMode(ctx, a.id, time.Second, 1)
			requireExpiredRecall(t, result, err)
			if len(result.UnsettledCalls) != 0 || strings.Contains(result.Error, "secret") {
				t.Fatalf("settled receipt retained old audit or errors: %+v", result)
			}
		}
		if roster := e.CodeModeCells(run.sessionID); len(roster) != 2 {
			t.Fatalf("expired terminals should not appear in the roster: %+v", roster)
		}
		for _, entry := range []struct {
			a   *codeModeAsyncCell
			ctx context.Context
		}{{ordinary, asyncCodeContext(run.sessionID, "")}, {other, otherCtx}} {
			result, err := e.WaitCodeMode(entry.ctx, entry.a.id, 0, 0)
			if err != nil || result.IsError || partsText(result) != entry.a.id+" output" {
				t.Fatalf("unrelated output disappeared: %+v (%v)", result, err)
			}
		}
	})
}

func TestCodeModeRecallRetentionBlocksStateWrites(t *testing.T) {
	for _, tc := range []struct {
		name, delta string
		wantFailure bool
	}{
		{"empty", `{"set":{},"delete":[]}`, false},
		{"set", `{"set":{"secret":"recalled"},"delete":[]}`, true},
		{"delete", `{"set":{},"delete":["existing"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newCodeEngine()
				run := &recallRun{sessionID: "state"}
				a, ctx := recallRetentionCell(e, run, "cell", true)
				store := e.codeModeSessions.store
				if tc.name == "delete" {
					if _, _, err := store.Apply(run.sessionID, json.RawMessage(`{"set":{"existing":42}}`), nil); err != nil {
						t.Fatal(err)
					}
				}
				before := string(store.State(run.sessionID))
				a.finish(codemode.Result{Status: "completed", StateCommitted: true, State: json.RawMessage(tc.delta)})
				result, err := e.WaitCodeMode(context.WithoutCancel(ctx), a.id, 0, 0)
				if err != nil || !result.RecallOutput || result.IsError != tc.wantFailure || result.StateCommitted || result.StateBytes != 0 || string(store.State(run.sessionID)) != before {
					t.Fatalf("unexpected state commit receipt: %+v (%v); store=%s", result, err, store.State(run.sessionID))
				}
				if tc.wantFailure && (result.Status != "failed" || result.ErrorCode != "state_commit_failed" || !strings.Contains(result.Error, "recall_state_blocked")) {
					t.Fatalf("expected explicit state refusal: %+v", result)
				}
				if !tc.wantFailure && (result.Status != "completed" || store.sessions[run.sessionID] != nil) {
					t.Fatalf("empty completion still called Apply: %+v", result)
				}
			})
		})
	}
}
