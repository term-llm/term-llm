package session

import (
	"context"
	"errors"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/notificationdb"
)

func saveNotificationSteeringOriginTx(ctx context.Context, q sqliteQueryExecer, e PendingSteering) error {
	origin := e.NotificationOrigin
	if origin == nil {
		if value, ok := NotificationOriginFromContext(ctx); ok {
			origin = &value
		}
	}
	err := notificationdb.SaveSteeringOriginTx(ctx, q, e.SessionID, e.ID, origin, e.Origin == engine.SteeringOriginUser)
	if errors.Is(err, notificationdb.ErrSteeringOriginConflict) {
		return ErrSteeringConflict
	}
	return err
}

type initialSteeringKey struct{}
type initialSteering struct {
	ids           []string
	recoverUnsent bool
}

// WithInitialSteering identifies just the new user inputs when a run opens by
// rewriting history. Recovered input keeps its original client message ID.
func WithInitialSteering(ctx context.Context, ids []string, recoverUnsent bool) context.Context {
	return context.WithValue(ctx, initialSteeringKey{}, initialSteering{ids, recoverUnsent})
}

func consumeSteeringTx(ctx context.Context, q sqliteQueryExecer, sessionID, id string) error {
	if id == "" {
		return nil
	}
	initial, _ := ctx.Value(initialSteeringKey{}).(initialSteering)
	if initial.recoverUnsent {
		// Recovery is a new human turn, with its own notification origin. Only
		// one device may take this row, in the same transaction as the input.
		if len(initial.ids) != 1 || initial.ids[0] != id {
			return ErrSteeringConflict
		}
		return deleteUnsentSteering(ctx, q, sessionID, id)
	}
	fence, _ := ResponseRunFenceFromContext(ctx)
	if err := notificationdb.IncorporateSteeringTx(ctx, q, sessionID, id, fence.ResponseID); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM session_pending_steering WHERE session_id=? AND id=?`, sessionID, id)
	return err
}
