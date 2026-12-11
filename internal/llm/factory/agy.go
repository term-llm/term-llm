package factory

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp/agybound"
)

// NewAgyProvider always uses the official ACP harness. Only an explicitly
// bound configuration delegates its launches to a shared-login proxy.
func NewAgyProvider(cfg *config.ProviderConfig) (*agyacp.Provider, error) {
	return NewAgyProviderFor("agy-bin", cfg)
}

// NewAgyProviderFor is NewAgyProvider with the configured profile name for
// compatibility diagnostics.
func NewAgyProviderFor(name string, cfg *config.ProviderConfig) (*agyacp.Provider, error) {
	if cfg == nil {
		cfg = &config.ProviderConfig{}
	}
	if name == "" {
		name = "agy-bin"
	}
	validateCfg := *cfg
	if validateCfg.Type == "" {
		validateCfg.Type = config.ProviderTypeAgyBin
	}
	if err := config.ValidateProviderCompatibility(name, &validateCfg); err != nil {
		return nil, err
	}
	root, err := cfg.AgyProxyRoot()
	if err != nil {
		return nil, err
	}
	if root == "" {
		return agyacp.New(cfg.Model, cfg.Env)
	}
	route, err := agybound.New(root)
	if err != nil {
		return nil, err
	}
	return agyacp.NewWithRoute(cfg.Model, cfg.Env, route)
}

// agyRefreshRetryInterval stops a failing catalog refresh (for example an
// unreachable credential proxy) from delaying every shell completion.
const agyRefreshRetryInterval = 10 * time.Minute

// RefreshAgyModelsIfStale refreshes the selected account's catalog. Bound
// accounts use a cache scoped to their proxy route and caller, never the
// personal catalog.
func RefreshAgyModelsIfStale(ctx context.Context, cfg config.ProviderConfig) error {
	p, err := NewAgyProvider(&cfg)
	if err != nil {
		return err
	}
	key := p.CatalogCacheKey()
	cached, err := cache.ReadModelCache(key)
	if err == nil && cache.IsCacheValid(cached) && (len(cached.Models) > 0 || len(cached.ModelInfos) > 0) {
		return nil
	}
	attemptKey := key + "-refresh-attempt"
	if attempt, err := cache.ReadModelCache(attemptKey); err == nil && time.Since(attempt.FetchedAt) < agyRefreshRetryInterval {
		return nil
	}
	_ = cache.WriteModelCache(attemptKey, nil)
	_, err = p.ListModels(ctx)
	return err
}
