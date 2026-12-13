package engine

import (
	"context"
	"errors"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const SteeringInterruptionNotice = "The previous run was interrupted to deliver pending steering. Partial actions may have completed and independent background processes may still be running. Check state before repeating side effects."

var ErrSteeringTransition = errors.New("steering transition in progress")

// SteeringTransition is an exclusive, generation-local ownership token. A
// snapshot remains frozen until rollback or explicit replacement handoff.
type SteeringTransition struct {
	OperationID string
	Fence       int64
}

type SteeringAvailability struct {
	Protocol          int    `json:"protocol"`
	CanSteer          bool   `json:"can_steer"`
	CanRush           bool   `json:"can_rush"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// Rush uses ordinary cancellation followed by the next conversation request.
// Provider-specific resume IDs and history replay stay owned by each adapter.
func (e *Engine) steeringAvailabilityLocked() SteeringAvailability {
	a := SteeringAvailability{Protocol: 1, CanSteer: e.steeringRunState == steeringRunAccepting}
	switch {
	case e.steeringTransition != nil:
		a.CanSteer = false
		a.UnavailableReason = "transition_in_progress"
	case !a.CanSteer:
		a.UnavailableReason = "run_not_consuming"
	default:
		a.CanRush = true
	}
	return a
}
func (e *Engine) SteeringAvailability() SteeringAvailability {
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return e.steeringAvailabilityLocked()
}
func (e *Engine) FreezeSteering(owner SteeringTransition) ([]QueuedSteering, error) {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	if owner.OperationID == "" || owner.Fence <= 0 {
		return nil, ErrSteeringTransition
	}
	a := e.steeringAvailabilityLocked()
	if !a.CanRush {
		return nil, errors.New(a.UnavailableReason)
	}
	entries := append([]QueuedSteering(nil), e.pendingSteering...)
	eligible := false
	for _, entry := range entries {
		eligible = eligible || entry.Origin.EligibleForRush()
	}
	if !eligible {
		return nil, nil
	}
	e.steeringTransition = &owner
	e.steeringTransitionDone = make(chan struct{})
	return entries, nil
}

// ReleaseSteeringFreeze rolls admission back without moving input or changing
// identity. On successful handoff, consume removes only this owner's snapshot.
func (e *Engine) ReleaseSteeringFreeze(owner SteeringTransition, consume bool) bool {
	return e.releaseSteeringFreeze(owner, consume, consume)
}

// ParkSteeringFreeze drops this owner's frozen queue without marking it
// committed. The caller is responsible for parking its durable rows and
// preventing the stopped source from resuming on release.
func (e *Engine) ParkSteeringFreeze(owner SteeringTransition) bool {
	return e.releaseSteeringFreeze(owner, true, false)
}

func (e *Engine) releaseSteeringFreeze(owner SteeringTransition, discard, commit bool) bool {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	if e.steeringTransition == nil || *e.steeringTransition != owner {
		return false
	}
	if commit {
		for _, entry := range e.pendingSteering {
			e.rememberCommittedSteeringIDLocked(entry.ID)
		}
	}
	if discard {
		e.pendingSteering = nil
	}
	e.steeringTransition = nil
	close(e.steeringTransitionDone)
	e.steeringTransitionDone = nil
	return true
}

// Dispatch waits on admission rather than manufacturing a cancellation before
// durable intent exists. Rollback wakes the source with its original queue.
func (e *Engine) awaitSteeringDispatch(ctx context.Context) error {
	id := core.SessionIDFromContext(ctx)
	for {
		e.callbackMu.RLock()
		done := e.steeringTransitionDone
		interrupted := e.sessionWorkFencedLocked(id)
		e.callbackMu.RUnlock()
		if interrupted {
			return context.Canceled
		}
		if done == nil {
			return ctx.Err()
		}
		if err := WaitForSettlement(ctx, done); err != nil {
			return err
		}
	}
}

// WaitSteeringSettlement is independent of synthetic tool results. The freeze
// remains installed until actual execution has drained; timeout never opens it.
func (e *Engine) WaitSteeringSettlement(ctx context.Context, owner SteeringTransition) error {
	e.callbackMu.RLock()
	if e.steeringTransition == nil || *e.steeringTransition != owner {
		e.callbackMu.RUnlock()
		return ErrSteeringTransition
	}
	done := e.toolWork.done
	e.callbackMu.RUnlock()
	return WaitForSettlement(ctx, done)
}

func (e *Engine) SteeringTransitioning() bool {
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return e.steeringTransition != nil
}

// Producers derive review provenance from typed review parts, never ID prefixes.
func SteeringOriginForMessage(message core.Message) SteeringOrigin {
	for _, part := range message.Parts {
		if part.Type == core.PartDiffComment {
			return SteeringOriginReview
		}
	}
	return SteeringOriginUser
}

// ActiveToolExecutions counts actual Execute lifetimes, not cancelled callers.
func (e *Engine) ActiveToolExecutions() int {
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return e.toolWork.active
}
