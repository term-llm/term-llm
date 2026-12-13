package commitops

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/commitworkflow"
	"github.com/term-llm/term-llm/internal/gitcommit"
)

// Neither Git object IDs nor paths are accepted from the browser. Even manual
// edits address only the conflict regions in a server-owned operation result.
type recoveryRequest struct {
	SourceID    string            `json:"source_id"`
	Action      string            `json:"action"`
	Instruction string            `json:"instruction,omitempty"`
	Edits       map[string]string `json:"edits,omitempty"`
}

func (b commitOperationBody) validKind() bool {
	switch b.Kind {
	case "", "commit":
		return b.Publish == nil && b.Recovery == nil
	case "push", "pr":
		return b.Publish != nil && b.Recovery == nil
	case "recovery":
		return b.Publish == nil && b.Recovery != nil && b.Recovery.valid()
	}
	return false
}

func (r recoveryRequest) valid() bool {
	if r.SourceID == "" || len(r.SourceID) > 128 || len(r.Instruction) > 16<<10 {
		return false
	}
	switch r.Action {
	case "rebase", "approve":
		return r.Instruction == "" && len(r.Edits) == 0
	case "revise":
		return (strings.TrimSpace(r.Instruction) != "") != (len(r.Edits) > 0)
	}
	return false
}

func (r recoveryRequest) accepts(src *gitcommit.Recovery) bool {
	switch r.Action {
	case "rebase":
		return src.State == "behind"
	case "approve":
		return src.CanApprove()
	case "revise":
		if src.State != "review" && src.State != "manual" && src.State != "question" {
			return false
		}
		for key := range r.Edits {
			if !slices.ContainsFunc(src.Hunks, func(h gitcommit.RecoveryHunk) bool { return h.ID == key }) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Component) recoverySourceLocked(sessionID string, req *recoveryRequest) (gitcommit.Recovery, error) {
	if req == nil {
		return gitcommit.Recovery{}, nil
	}
	op := s.commitOperations[operationMapKey(sessionID, req.SourceID)]
	if op == nil || op.SessionID != sessionID || op.SupersededBy != "" || op.PublishResult == nil || op.PublishResult.Pushed || op.PublishResult.Recovery == nil || !req.accepts(op.PublishResult.Recovery) {
		return gitcommit.Recovery{}, &gitcommit.Error{Kind: gitcommit.ErrStale, Message: "This push recovery is no longer available for that action. Reopen the latest proposal or check the branch and retry Push."}
	}
	// Published operation results are immutable: concurrent reconnects and
	// persistence must never observe a partially revised proposal.
	src := *op.PublishResult.Recovery
	src.Hunks = slices.Clone(src.Hunks)
	src.Losses = slices.Clone(src.Losses)
	return src, nil
}

// Keep idempotent replay and reconnect working without accumulating conflict
// code for every revision in the session's persisted operation history.
func (s *Component) supersedeRecoveryLocked(sessionID, previousID string, op *serveCommitOperation) {
	result := op.PublishResult
	if !result.Pushed && result.Recovery == nil && result.HeadOID == "" {
		return
	}
	prev := s.commitOperations[operationMapKey(sessionID, previousID)]
	prev.SupersededBy = op.ID
	// Replace rather than mutate a result which may still be serialized by a GET.
	stripped := *prev.PublishResult
	stripped.Recovery = nil
	prev.PublishResult = &stripped
}

func (s *Component) recoverPush(ctx context.Context, repo *gitcommit.Repository, op *serveCommitOperation, req recoveryRequest, src gitcommit.Recovery) (*gitcommit.PublishResult, error) {
	if req.Action != "approve" {
		candidate, err := s.prepareRecovery(ctx, repo, op, req, src)
		// Cancellation and the hand-off to publication must be atomic. Once
		// this point is crossed a disconnect cannot interrupt a real push.
		s.commitMu.Lock()
		cancel := op.cancelPrepare
		op.cancelPrepare = nil
		s.commitMu.Unlock()
		defer cancel()
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, errors.New("Recovery timed out. Nothing was pushed.")
			}
			return nil, errors.New("Recovery cancelled. Nothing was pushed.")
		}
		if err != nil {
			return nil, err
		}
		if candidate.State != "clean" {
			return &gitcommit.PublishResult{Branch: src.Target, Recovery: &candidate}, nil
		}
		if req.Action != "rebase" || len(candidate.Hunks) > 0 {
			return nil, errors.New("The proposed changes no longer match the original conflict. Review the branch and retry Push.")
		}
		src = candidate
		// Only the preparation has a cancellation deadline. Git publication owns its own bounds.
		ctx = context.WithoutCancel(ctx)
	}
	if blocker := s.checkoutActivity(op.SessionID, op.checkoutRoot); blocker != nil {
		return nil, errors.New(blocker.message(ctx, s.host, op.SessionID))
	}
	// The session may have changed workspaces while a proposal was prepared.
	_, current, err := s.commitRepository(ctx, op.SessionID)
	if err != nil {
		return nil, err
	}
	if current.CheckoutID() != repo.CheckoutID() {
		return nil, errors.New("Checkout changed. Nothing was pushed.")
	}
	published, err := current.PublishRecovery(ctx, src)
	return &published, err
}

func (s *Component) prepareRecovery(ctx context.Context, repo *gitcommit.Repository, op *serveCommitOperation, req recoveryRequest, src gitcommit.Recovery) (gitcommit.Recovery, error) {
	if err := repo.ValidateRecovery(ctx, src); err != nil {
		return gitcommit.Recovery{}, err
	}
	progress := func(message string) {
		s.commitMu.Lock()
		op.RecoveryProgress = message
		s.commitMu.Unlock()
	}
	sessionID := op.SessionID
	root := repo.CheckoutRoot()
	check := gitcommit.RecoveryChecks(s.host.RecoveryTestCommand(root))
	return repo.PrepareRecovery(ctx, src, gitcommit.RecoveryOptions{
		Instruction: req.Instruction, Edits: req.Edits,
		Resolve: func(ctx context.Context, prompt gitcommit.RecoveryPrompt) (gitcommit.RecoveryAnswer, error) {
			progress("The changes overlap. AI is working out how to combine them…")
			runner, err := s.host.ChildRunner(ctx, sessionID)
			if err != nil {
				return gitcommit.RecoveryAnswer{}, err
			}
			return commitworkflow.ResolveRecovery(ctx, commitworkflow.Request{ParentSessionID: sessionID, CheckoutDir: root, Runner: runner}, prompt)
		},
		Check: func(ctx context.Context, dir, remoteOID, candidateOID string) (string, string) {
			progress("Checking the proposed fix in a temporary checkout…")
			return check(ctx, dir, remoteOID, candidateOID)
		},
	})
}

// HandleCancelRecovery only interrupts isolated preparation. Local commit,
// adoption and network push continue to a classified outcome as before.
func (s *Component) HandleCancelRecovery(w http.ResponseWriter, sessionID, operationID string) {
	s.commitMu.Lock()
	op := s.commitOperations[operationMapKey(sessionID, operationID)]
	if op == nil || op.cancelPrepare == nil {
		s.commitMu.Unlock()
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "Preparation already ended. Reconnect to see the outcome.")
		return
	}
	op.cancelPrepare()
	snapshot := *op
	s.commitMu.Unlock()
	wire.WriteJSON(w, http.StatusAccepted, snapshot)
}
