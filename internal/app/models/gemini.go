package models

import (
	"context"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// Keep the cache destination with the client, not the mutable credential source.
// A successful request must never populate another account's offline picker.
type geminiModelLister struct {
	client   ModelLister
	cacheKey string
}

func newGeminiModelLister(pc config.ProviderConfig) (ModelLister, error) {
	client, key, err := llm.GeminiDiscoveryScope(pc)
	if err != nil {
		return nil, err
	}
	return geminiModelLister{client, key}, nil
}

func (l geminiModelLister) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	models, err := l.client.ListModels(ctx)
	if err == nil {
		_ = llm.WriteGeminiCatalog(l.cacheKey, models)
	}
	return models, err
}
