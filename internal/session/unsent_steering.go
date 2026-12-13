package session

import (
	"context"
	"database/sql"

	"github.com/term-llm/term-llm/internal/llm/engine"
)

// UnsentSteeringStore owns recoverable user input outside the runnable queue.
// Keep the original row (including rich parts, identity and acceptance order);
// a later Enter must neither claim it nor silently discard it.
type UnsentSteeringStore interface {
	ParkPendingSteering(context.Context, string) error
	ListUnsentSteering(context.Context, string) ([]PendingSteering, error)
	DeleteUnsentSteering(context.Context, string, string) error
}

func AsUnsentSteeringStore(store Store) (UnsentSteeringStore, bool) {
	if logging, ok := store.(*LoggingStore); ok {
		return AsUnsentSteeringStore(logging.Store)
	}
	s, ok := store.(UnsentSteeringStore)
	return s, ok
}

func (s *SQLiteStore) ListUnsentSteering(ctx context.Context, sid string) ([]PendingSteering, error) {
	return s.listSteering(ctx, sid, true)
}

func (s *SQLiteStore) DeleteUnsentSteering(ctx context.Context, sid, id string) error {
	return deleteUnsentSteering(ctx, s.db, sid, id)
}

func deleteUnsentSteering(ctx context.Context, q sqliteQueryExecer, sid, id string) error {
	result, err := q.ExecContext(ctx, `DELETE FROM session_pending_steering WHERE session_id=? AND id=? AND owner_kind='unsent'`, sid, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrSteeringConflict
	}
	return nil
}

func (s *SQLiteStore) ParkPendingSteering(ctx context.Context, sid string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := parkSteeringTx(ctx, tx, sid, "", "", 0); err != nil {
		return err
	}
	return tx.Commit()
}

// Never offer a job notification as human guidance. A frozen handoff may only
// be retired by the same owner that won the operation CAS.
func parkSteeringTx(ctx context.Context, tx *sql.Tx, sid, kind, id string, fence int64) error {
	const owned = ` WHERE session_id=? AND owner_kind=? AND owner_id=? AND owner_fence=?`
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_pending_steering`+owned+` AND origin=?`, sid, kind, id, fence, engine.SteeringOriginJobNotification); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE session_pending_steering SET owner_kind='unsent',owner_id='',owner_fence=0`+owned, sid, kind, id, fence)
	return err
}

func parkRushTx(ctx context.Context, tx *sql.Tx, op *RushOperation) error {
	if err := parkSteeringTx(ctx, tx, op.SessionID, "rush", op.RequestID, op.Fence); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE session_rush_entries SET disposition='released' WHERE session_id=? AND request_id=? AND disposition='claimed'`, op.SessionID, op.RequestID)
	return err
}
