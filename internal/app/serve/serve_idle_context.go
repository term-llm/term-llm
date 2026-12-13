package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/runtime"
	appserver "github.com/term-llm/term-llm/internal/app/serve/server"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
)

// Only the interactive owner endpoint may put a policy on a newly admitted
// run. Replays never get here, and recovery/rush/delegates own their own inputs.
func (s *serveServer) responseIdleContextPolicy(ctx context.Context, r *http.Request, rr resolvedResponsesRequest, stateful bool, swap *responseModelSwapExecution, claims *followUpClaimLease) *wire.IdleContextPolicy {
	req := rr.req
	_, linked := linkeddevices.DeviceFromRequest(r)
	if len(req.ContextPolicy) == 0 || linked || !req.Stream || !s.ownerWebHistory(ctx, rr.firstParty && stateful) || !s.idleContextBrowserRequest(r) {
		return nil
	}
	if rr.replaceHistory || rr.durableRuntime || rr.previousResponseID == "" || req.Branch || req.RecoverUnsent || req.ModelSwap != nil || swap != nil || claims != nil || req.Persistent {
		return nil
	}
	if _, effortChange := ctx.Value(responseEffortChangeKey{}).(*responseEffortChange); effortChange || !wire.IdleContextHumanInput(rr.inputMessages) {
		return nil
	}
	return wire.ParseIdleContextPolicy(req.ContextPolicy)
}

// The UI version identifies the protocol, not browser or owner authority.
func (s *serveServer) idleContextBrowserRequest(r *http.Request) bool {
	browser := strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") || strings.TrimSpace(r.Header.Get("Origin")) != ""
	return browser && s.requestAuthorized(r) && appserver.BrowserMutationAllowed(r, nil, s.cfg.publicURL, s.cfg.hubURL)
}

// prepareAdmittedRunHistory runs under the runtime lock after successful
// response admission and setup, before any provider checkpoint is restored.
func (rt *serveRuntime) prepareAdmittedRunHistory(ctx context.Context, spec *serveRunSpec, req *core.Request, input []core.Message) (serveRunHistoryPreparation, error) {
	prepared, rowID, err := rt.tryIdleContext(ctx, *spec, req, input, time.Now())
	if err != nil {
		return serveRunHistoryPreparation{}, fmt.Errorf("%w: save idle context: %w", errServeSessionPersistence, err)
	}
	if rowID > 0 {
		spec.idleOpeningRowID = rowID
		return prepared, nil
	}
	return rt.prepareRunHistory(ctx, *spec, req.SessionID, input, req, time.Now), nil
}

func (rt *serveRuntime) tryIdleContext(ctx context.Context, spec serveRunSpec, req *core.Request, input []core.Message, now time.Time) (serveRunHistoryPreparation, int64, error) {
	var empty serveRunHistoryPreparation
	run := responseRunFromContext(ctx)
	if run == nil || run.idleContextPolicy == nil || run.sessionID != req.SessionID {
		return empty, 0, nil
	}
	policy := run.idleContextPolicy
	run.idleContextPolicy = nil // Never retry the hint on a second pass or resume.
	store, ok := session.AsIdleContextStore(rt.store)
	if !ok || !rt.canApplyIdleContext(ctx, run, spec, req, input) || !rt.compacting.CompareAndSwap(false, true) {
		return empty, 0, nil
	}
	defer rt.compacting.Store(false)
	if rt.hasActiveSideQuestion() || rt.cellsProtectRuntime() || rt.hasPendingIdleContextInteraction() {
		return empty, 0, nil
	}
	previousRowID, _ := parseDurableResponseMessageID(run.previousResponseID)
	anchor, summary := runtime.PrepareIdleContext(ctx, store, req.SessionID, run.id, run.previousResponseID, previousRowID, run.startedRev,
		now.Add(-time.Duration(policy.IdleHours)*time.Hour), policy.RetainTurns, policy.RetainTokens)
	if anchor.RowID == 0 {
		return empty, 0, nil
	}
	return rt.commitIdleContext(ctx, store, run.startedRev, anchor, req, input, summary)
}

func (rt *serveRuntime) canApplyIdleContext(ctx context.Context, run *responseRun, spec serveRunSpec, req *core.Request, input []core.Message) bool {
	if ctx.Err() != nil || !run.ownerWeb || run.linkedDeviceID != "" || run.activeParent != nil || run.recoverUnsent || !run.atomicTranscriptFencing {
		return false
	}
	if !spec.stateful || !spec.persisted || spec.replaceHistory || spec.batchInitial || req.Resume != nil || !wire.IdleContextHumanInput(input) {
		return false
	}
	if rt.platform != "web" || rt.sessionMeta == nil || rt.sessionMeta.IsSubagent || rt.borrowedEngine || rt.admittedActivity.Load() > 0 || rt.swapCandidate.Load() || !rt.historyPersisted || rt.provider == nil || rt.engine == nil {
		return false
	}
	if rt.provider.Capabilities().ManagesOwnContext {
		return false
	}
	_, resettable := rt.provider.(interface{ ResetConversation() })
	_, checkpoints := rt.provider.(core.ProviderStateImporter)
	return resettable || !checkpoints
}

func (rt *serveRuntime) hasPendingIdleContextInteraction() bool {
	rt.askUserMu.Lock()
	asks := len(rt.pendingAskUsers)
	rt.askUserMu.Unlock()
	rt.approvalMu.Lock()
	approvals := len(rt.pendingApprovals)
	rt.approvalMu.Unlock()
	return asks > 0 || approvals > 0 || rt.hasActiveRun()
}

func (rt *serveRuntime) commitIdleContext(ctx context.Context, store *session.SQLiteStore, rev int64, anchor compactiondb.IdleAnchor, req *core.Request, input []core.Message, summary string) (serveRunHistoryPreparation, int64, error) {
	stagedReq := *req
	input, platform := rt.preparePlatformContext(input, rt.history, &stagedReq)
	result := runtime.IdleCompactionResult(summary, rt.history, platform != "")
	opening := make([]*session.Message, 0, len(input))
	for _, msg := range input {
		row := session.NewMessage(req.SessionID, msg, -1)
		row.TurnIndex = countUserMessages(result.NewMessages)
		opening = append(opening, row)
	}
	var rows []session.Message
	var refreshed *session.Session
	_, err := runResponseRunPersistence(ctx, nil, func(fence session.ResponseRunFence) (int64, error) {
		var committedRev int64
		var err error
		rows, refreshed, committedRev, err = store.ApplyIdleContextCompaction(session.WithResponseRunFence(ctx, fence), rt.sessionMeta, anchor, rev, result, opening)
		if errors.Is(err, compactiondb.ErrIdleIneligible) {
			return 0, nil // Guard rejected the optional cut before any write; use normal history.
		}
		return committedRev, err
	})
	if err != nil || len(rows) == 0 {
		return serveRunHistoryPreparation{}, 0, err
	}

	// No future restore can import the superseded checkpoint: SQLite cleared
	// it in the boundary transaction, and we reset the live engine here.
	rt.engine.ResetConversation()
	rt.installCompactedHistory(rows, refreshed, result)
	rt.updateSideQuestionConfig(stagedReq)
	rt.grantUploadedFileReads(input)
	*req = stagedReq
	return serveRunHistoryPreparation{rt: rt, baseHistory: rt.history, inputMessages: input, injectedPlatform: platform}, opening[len(opening)-1].ID, nil
}
