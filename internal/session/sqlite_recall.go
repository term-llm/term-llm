package session

import (
	"context"
	"encoding/json"

	"github.com/term-llm/term-llm/internal/session/recall"
)

// Don't emulate unsupported projections on a legacy read-only database.
func (s *SQLiteStore) supportsRecall() bool {
	return s != nil && s.hasShare && s.hasCompactionSeq && s.hasCompactionCount && s.hasOrigin && s.hasMessageCompactionTail && s.hasMessageClientID && s.hasGeneratedTitles && s.hasLastMessageAt && s.hasLastUserMessageAt
}

// Before v69 there is no way to apply the personal-store veto. Keep
// current-chat recall, but never grant history on those read-only stores.
func (s *SQLiteStore) recallAccess(a recall.Access) recall.Access {
	if !s.hasAuthors {
		a.HistoryAgent = ""
	}
	return a
}

func (s *SQLiteStore) RecallCapabilities(ctx context.Context, a recall.Access) (recall.Capabilities, error) {
	if !s.supportsRecall() {
		return recall.Capabilities{}, nil
	}
	return recall.Probe(ctx, s.queryDB(), s.recallAccess(a))
}

func (s *SQLiteStore) Recall(ctx context.Context, a recall.Access, req recall.Request) (json.RawMessage, error) {
	if !s.supportsRecall() {
		return nil, ErrTranscriptRevisionUnsupported
	}
	namespace, err := SessionInputStoreIdentity(s)
	if err != nil {
		return nil, err
	}
	a.StoreIdentity = namespace
	return recall.Execute(ctx, s.queryDB(), s.recallAccess(a), req)
}

func (s *LoggingStore) RecallCapabilities(ctx context.Context, a recall.Access) (recall.Capabilities, error) {
	if store, ok := s.Store.(recall.Store); ok {
		return store.RecallCapabilities(ctx, a)
	}
	return recall.Capabilities{}, nil
}

func (s *LoggingStore) Recall(ctx context.Context, a recall.Access, req recall.Request) (json.RawMessage, error) {
	if store, ok := s.Store.(recall.Store); ok {
		return store.Recall(ctx, a, req)
	}
	return nil, ErrTranscriptRevisionUnsupported
}
