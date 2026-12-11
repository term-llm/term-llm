package serve

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/mentionsearch"
	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mentions"
)

func (s *serveServer) ResolveMentionCatalog(provider string, live bool, now time.Time) mentionsearch.ModelCatalog {
	rowsKey, snapshotKey := provider, provider
	refresh := func(ctx context.Context) []mentions.ModelOption { return s.refreshMentionModels(ctx, provider) }
	resolveGemini := modelcatalog.ResolveGeminiOffline
	if live {
		resolveGemini = modelcatalog.ResolveGemini
	}
	if catalog, ok := resolveGemini(s.cfgRef, provider); ok {
		if catalog.Key == "" {
			return mentionsearch.ModelCatalog{Options: llm.MentionModelOptions(s.cfgRef, provider, catalog.Local)}
		}
		// Picker rows are scope-wide, but mention options apply the named provider's aliases and policy.
		rowsKey, snapshotKey = catalog.RowsKey(), provider+"\x00"+catalog.Key
		// Use the client resolved for this key even if credentials rotate before the refresh starts.
		refresh = func(ctx context.Context) []mentions.ModelOption {
			ctx, cancel := s.contextWithShutdown(ctx)
			defer cancel()
			if models := s.listGeminiModels(ctx, provider, catalog); ctx.Err() == nil && len(models) != 0 {
				return llm.MentionModelOptions(s.cfgRef, provider, models)
			}
			return nil
		}
	}
	if rows := s.cachedMentionModels(rowsKey, now); len(rows) != 0 {
		return mentionsearch.ModelCatalog{Options: llm.MentionModelOptions(s.cfgRef, provider, rows)}
	}
	return mentionsearch.ModelCatalog{SnapshotKey: snapshotKey, Refresh: refresh}
}

func (s *serveServer) cachedMentionModels(key string, now time.Time) []core.ModelInfo {
	if !s.modelsMu.TryLock() {
		return nil
	}
	defer s.modelsMu.Unlock()
	if rows, fresh := s.modelsCache.Snapshot(key, now); fresh {
		// The cache replaces whole entries and never mutates their rows.
		return rows
	}
	return nil
}

func (s *serveServer) refreshMentionModels(ctx context.Context, provider string) []mentions.ModelOption {
	ctx, cancel := s.contextWithShutdown(ctx)
	defer cancel()
	models, effective, err := s.listModels(ctx, provider, false)
	if err != nil || ctx.Err() != nil || len(models) == 0 {
		return nil
	}
	return llm.MentionModelOptions(s.cfgRef, effective, models)
}
