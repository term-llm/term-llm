package llm

import (
	"context"
	"errors"
	"time"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const geminiCatalogRetryInterval = 30 * time.Second

// ListGeminiModelsForRefresh throttles failed automatic probes across picker
// requests and short-lived completion processes. key must be the opaque key
// from GeminiDiscoveryScope for this lister. Explicit listings bypass it.
func ListGeminiModelsForRefresh(ctx context.Context, key string, list func(context.Context) ([]core.ModelInfo, error)) ([]core.ModelInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	failureKey := key + "-refresh-failure"
	if marker, err := cache.ReadModelCache(failureKey); err == nil {
		if age := time.Since(marker.FetchedAt); age >= 0 && age < geminiCatalogRetryInterval {
			return nil, errors.New("Gemini catalog refresh recently failed")
		}
	}
	models, err := list(ctx)
	if cause := ctx.Err(); cause != nil {
		models, err = nil, cause // distinguish cancelled callers from timed-out automatic probes
	}
	if err == nil && len(models) == 0 {
		err = errors.New("no Gemini models support generateContent")
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		// Best effort. Never overwrite the last successful catalog with a failure.
		_ = cache.WriteModelCache(failureKey, nil)
	}
	return models, err
}
