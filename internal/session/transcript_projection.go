package session

import (
	"context"
	"errors"
	"fmt"
)

var ErrTranscriptProjectionChanged = errors.New("transcript changed while loading bodies")

// ReadTranscriptProjection selects body ranges from a coherent snapshot. The selector
// must be pure: SQLite calls it inside the read transaction, other stores may retry it.
func ReadTranscriptProjection(
	ctx context.Context,
	indexer TranscriptIndexer,
	sessionID string,
	selectRanges func(TranscriptSnapshot) []TranscriptRange,
) (TranscriptSnapshot, []Message, error) {
	if sqlite, ok := indexer.(*SQLiteStore); ok {
		return sqlite.transcriptProjection(ctx, sessionID, selectRanges)
	}
	if logged, ok := indexer.(*LoggingStore); ok {
		if sqlite, ok := logged.Store.(*SQLiteStore); ok {
			snapshot, messages, err := sqlite.transcriptProjection(ctx, sessionID, selectRanges)
			logged.logOnce("ReadTranscriptProjection", err)
			return snapshot, messages, err
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		snapshot, err := indexer.GetTranscriptSnapshot(ctx, sessionID)
		if err != nil {
			return TranscriptSnapshot{}, nil, fmt.Errorf("get transcript snapshot: %w", err)
		}
		rev, messages, err := indexer.GetMessagesByTranscriptRanges(ctx, sessionID, selectRanges(snapshot))
		if err != nil {
			return TranscriptSnapshot{}, nil, fmt.Errorf("get transcript bodies: %w", err)
		}
		if rev == snapshot.Rev {
			return snapshot, messages, nil
		}
	}
	return TranscriptSnapshot{}, nil, ErrTranscriptProjectionChanged
}
