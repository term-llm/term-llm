package run

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

// InterruptConversation signals work detached from the foreground response.
// Cancel the foreground separately before waiting. A final sweep catches spawns already entering admission.
func InterruptConversation(eng *engine.Engine, parent string, sourceDone <-chan struct{}) func(context.Context) error {
	waitWork := eng.InterruptSessionWork(parent)
	tools.StopAgentsForParent(parent)
	return func(ctx context.Context) error {
		if err := engine.WaitForSettlement(ctx, sourceDone); err != nil {
			return err
		}
		if err := waitWork(ctx); err != nil {
			return err
		}
		if err := eng.InterruptSessionWork(parent)(ctx); err != nil {
			return err
		}
		// Each joining generation can finish admitting its own children.
		for ctx.Err() == nil && len(tools.StopAgentsForParent(parent)(ctx)) != 0 {
		}
		return ctx.Err()
	}
}

// SuppressConversationWakes keeps completed generations inspectable but inert.
func SuppressConversationWakes(ctx context.Context, store session.Store, id string) error {
	if delivery := session.AsAgentRunDeliveryStore(store); delivery != nil && id != "" {
		return delivery.SuppressPendingAgentWakes(ctx, id)
	}
	return nil
}

func PauseGoal(ctx context.Context, store session.Store, sid string) error {
	if store == nil || sid == "" {
		return nil
	}
	sess, err := store.Get(ctx, sid)
	if err != nil {
		return err
	}
	if sess.Goal == nil || !sess.Goal.IsActive() {
		return nil
	}
	goal := sess.Goal.Clone()
	goal.Status = session.GoalStatusPaused
	goal.PausedAt = time.Now()
	goal.UpdatedAt = goal.PausedAt
	goal.LastReason = "paused because the conversation was interrupted"
	return session.UpdateGoal(ctx, store, sid, goal)
}

// RetrySettlement repeats bookkeeping only, never a provider or tool call.
// Ownership is retained until the write succeeds or the host shuts down.
func RetrySettlement(parent context.Context, fn func(context.Context) error) bool {
	for parent.Err() == nil {
		ctx, cancel := context.WithTimeout(parent, 4*time.Second)
		err := fn(ctx)
		cancel()
		if err == nil {
			return true
		}
		select {
		case <-parent.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// ParkRush waits for a terminal disposition, even if a concurrent Stop or
// initial-input commit won the compare-and-swap.
func ParkRush(ctx context.Context, store session.RushStore, op *session.RushOperation, status session.RushStatus, reason string) bool {
	if op == nil {
		return true
	}
	return RetrySettlement(ctx, func(ctx context.Context) error {
		current, err := store.GetRush(ctx, op.SessionID, op.RequestID)
		if err == nil && current.Status.Active() {
			_, err = store.AdvanceRush(ctx, current, status, reason)
		}
		return err
	})
}

func PendingSteeringRow(id string, entry engine.QueuedSteering) session.PendingSteering {
	return session.PendingSteering{SessionID: id, ID: entry.ID, Message: entry.Message, DisplayText: entry.DisplayText, Origin: entry.Origin, AttachmentSummary: core.MessageAttachmentSummary(entry.Message)}
}
