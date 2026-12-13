package engine

import (
	"encoding/json"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const recallExpiredCode = "recall_expired"

// expireRecall is called after the run has stopped admitting recall. A cell
// moves from live to terminal under s.mu, so the sweep cannot miss that move.
// Cancel outside the session lock; a cancellation can trigger VM completion.
func (s *codeModeSessions) expireRecall(run *recallRun) {
	if run == nil {
		return
	}
	s.mu.Lock()
	var cancel []*codeModeAsyncCell
	if owner := s.sessions[run.sessionID]; owner != nil {
		for _, a := range owner.live {
			if a.usedRecall(run) && a.purgeRecall() {
				cancel = append(cancel, a)
			}
		}
		for i, a := range owner.terminal {
			if a.usedRecall(run) {
				owner.terminal[i] = a.expiredRecallReceipt()
			}
		}
	}
	s.mu.Unlock()
	for _, a := range cancel {
		a.requestCancel()
	}
}

func (a *codeModeAsyncCell) usedRecall(run *recallRun) bool {
	c := a.capability
	if c == nil || c.recall != run {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recallTainted.Load()
}

func (a *codeModeAsyncCell) recallTainted() bool {
	return a.recallTombstone || (a.capability != nil && a.capability.recallTainted.Load())
}

func (a *codeModeAsyncCell) recallExpired() bool {
	return a.recallTombstone || (a.recallTainted() && a.capability.recall.ended.Load())
}

func (a *codeModeAsyncCell) recallUnavailable(observer *recallRun, tainted bool) bool {
	return tainted && (a.recallTombstone || a.capability.recall != observer || a.capability.recall.ended.Load())
}

// purgeRecall drops data already buffered by the VM. The ended flag also
// gates future emissions and reads, including those racing the sweep.
func (a *codeModeAsyncCell) purgeRecall() (running bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropRetainedLocked()
	a.err, a.errCode = "", ""
	a.reported = nil
	a.capability.mu.Lock()
	var pending []core.CodeModeCallOutcome
	if a.capability.live > 0 {
		pending = recallEffectReceipts(a.capability.outcomes)
	}
	a.capability.outcomes = pending
	a.capability.mu.Unlock()
	a.notifyLocked()
	return !a.done
}

// Once the actual-call leases settle, keep only a bounded tombstone. Late
// bridge work can no longer leave its audit or capability in the receipt.
func (a *codeModeAsyncCell) expiredRecallReceipt() *codeModeAsyncCell {
	a.purgeRecall()
	return &codeModeAsyncCell{
		sessions: a.sessions, id: a.id, sessionID: a.sessionID,
		started: a.started, ended: a.ended, changed: make(chan struct{}),
		done: true, observed: true, recallTombstone: true,
	}
}

func (a *codeModeAsyncCell) expiredRecallObservation(yield time.Duration, maxOutputTokens int) core.CodeModeCallResult {
	var unsettled []core.CodeModeCallOutcome
	if a.recallExpired() {
		unsettled = a.unsettledRecallEffects()
	}
	return core.CodeModeCallResult{
		CellID: a.id, Status: "failed", ErrorCode: recallExpiredCode,
		Error: "script output is available only within the run that used session recall", IsError: true,
		RecallOutput: true, UnsettledCalls: unsettled,
		Yield: yield, Elapsed: time.Since(a.started), MaxOutputTokens: maxOutputTokens,
	}
}

func (a *codeModeAsyncCell) expiredRecallSummary() core.CodeModeCellSummary {
	status := "cancelling"
	elapsed := time.Since(a.started)
	if a.done {
		status = "quarantined"
		elapsed = a.ended.Sub(a.started)
	}
	return core.CodeModeCellSummary{
		CellID: a.id, Status: status, Live: true,
		StartedAt: a.started.UnixMilli(), ElapsedMS: elapsed.Milliseconds(),
		UnsettledCalls: len(a.unsettledRecallEffects()),
	}
}

func (a *codeModeAsyncCell) unsettledRecallEffects() []core.CodeModeCallOutcome {
	if a.capability == nil {
		return nil
	}
	a.capability.mu.Lock()
	defer a.capability.mu.Unlock()
	if a.capability.live == 0 {
		return nil
	}
	return recallEffectReceipts(a.capability.outcomes)
}

func recallEffectReceipts(calls []core.CodeModeCallOutcome) []core.CodeModeCallOutcome {
	var pending []core.CodeModeCallOutcome
	for _, call := range calls {
		if recallToolBit(call.Name) == 0 && unresolvedAudit(call) {
			pending = append(pending, core.CodeModeCallOutcome{
				ID: call.ID, Name: call.Name, Status: call.Status, Outcome: "outcome_unknown",
			})
		}
	}
	return pending
}

// Successful tainted cells may read the existing snapshot, but even a deletion
// is a write. Parse the delta without calling Apply (including for an empty set).
func recallHasStateWrites(raw json.RawMessage) bool {
	var delta codemode.StateDelta
	return json.Unmarshal(raw, &delta) != nil || delta.Set == nil || len(delta.Set) != 0 || len(delta.Delete) != 0
}
