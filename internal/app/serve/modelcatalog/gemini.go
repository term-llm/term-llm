// Package modelcatalog prepares provider-scoped discovery and model rows for Web pickers.
package modelcatalog

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// Gemini is a native Gemini provider's catalog source: a live discovery scope
// when Key is set, otherwise authoritative Local rows.
type Gemini struct {
	Local  []core.ModelInfo
	Key    string // opaque llm.GeminiDiscoveryScope key
	lister interface {
		ListModels(context.Context) ([]core.ModelInfo, error)
	}
}

// ResolveGemini resolves the client and row-cache key together, not through the name-keyed
// inference factory cache. Rotation must take effect even while rows are fresh.
func ResolveGemini(cfg *config.Config, name string) (Gemini, bool) {
	if cfg == nil {
		return Gemini{}, false
	}
	pc := cfg.Providers[name]
	if config.InferProviderType(name, pc.Type) != config.ProviderTypeGemini {
		return Gemini{}, false
	}
	if cfg.ProviderProxyUnavailable(name) || cfg.ProviderDisabled(name) {
		return Gemini{}, true
	}
	if len(pc.Models) == 0 {
		if p, key, err := llm.GeminiDiscoveryScope(pc); err == nil {
			return Gemini{Key: key, lister: p}, true
		}
	}
	// Explicit lists are authoritative; an undiscoverable scope has nothing else.
	return Gemini{Local: llm.LocalDiscoveryModels(cfg, name)}, true
}

// RowsKey separates credential-scoped rows from ordinary provider-name cache entries.
func (g Gemini) RowsKey() string { return "\x00" + g.Key }

// Refresh lists a live scope, sharing its failure backoff with other discovery clients.
func (g Gemini) Refresh(ctx context.Context) ([]core.ModelInfo, error) {
	return llm.ListGeminiModelsForRefresh(ctx, g.Key, func(ctx context.Context) ([]core.ModelInfo, error) {
		// Only the listing gets this deadline: caller cancellation must not back off a scope.
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		rows, err := g.lister.ListModels(ctx)
		if err == nil {
			err = ctx.Err()
		}
		return rows, err
	})
}
