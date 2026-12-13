package session

import (
	"context"

	"github.com/term-llm/term-llm/internal/session/compactiondb"
)

// WithPendingAssistant marks a single compaction callback. On success the
// caller must keep updating this row instead of inserting a second copy.
// Unsupported stores keep their existing compaction behavior.
func WithPendingAssistant(ctx context.Context, store Store, sessionID string, id int64) (context.Context, bool) {
	if id <= 0 || sessionID == "" {
		return ctx, false
	}
	if logger, ok := store.(*LoggingStore); ok {
		return WithPendingAssistant(ctx, logger.Store, sessionID, id)
	}
	s, ok := store.(*SQLiteStore)
	if !ok || s == nil {
		return ctx, false
	}
	return compactiondb.WithPending(ctx, s.db, sessionID, id), true
}
