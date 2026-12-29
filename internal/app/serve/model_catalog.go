package serve

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func (s *serveServer) listModels(ctx context.Context, queryProvider string, fallback bool) ([]core.ModelInfo, string, error) {
	if queryProvider == "" {
		queryProvider = s.cfgRef.DefaultProvider
	}
	if catalog, ok := modelcatalog.ResolveGemini(s.cfgRef, queryProvider); ok {
		if err := llm.ProviderUnavailableError(s.cfgRef, queryProvider); err != nil {
			return nil, "", err
		}
		if s.cfgRef.ProviderProxyUnavailable(queryProvider) {
			return nil, "", errors.New("Gemini proxy route unavailable")
		}
		select {
		case <-s.shutdownCh:
			return nil, "", context.Canceled
		default:
		}
		models := s.listGeminiModels(ctx, catalog)
		if fallback && len(models) == 0 {
			models = llm.LocalDiscoveryModels(s.cfgRef, queryProvider)
		}
		return models, queryProvider, nil
	}
	provider, effectiveName, err := s.getModelsProvider(queryProvider)
	if errors.Is(err, llm.ErrSignInRequired) {
		if !fallback {
			return nil, queryProvider, nil
		}
		return llm.LocalDiscoveryModels(s.cfgRef, queryProvider), queryProvider, nil
	}
	if err != nil {
		return nil, "", err
	}

	// Catalog rows belong to the selected connection. In particular, the
	// global OpenRouter warm cache cannot stand in for a configured instance,
	// even when that instance uses the public API root.
	models, err := s.modelsCache.RefreshShared(ctx, effectiveName, modelcatalog.FreshFor(s.cfgRef, effectiveName), func(ctx context.Context) ([]core.ModelInfo, bool, error) {
		ctx, stop := s.contextWithShutdown(ctx)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return modelcatalog.List(ctx, provider)
	})
	s.logListingError(effectiveName, err)
	if fallback && len(models) == 0 {
		models = llm.LocalDiscoveryModels(s.cfgRef, effectiveName)
	}
	return models, effectiveName, nil
}

// listGeminiModels returns authoritative local rows or the scope's live rows.
func (s *serveServer) listGeminiModels(ctx context.Context, catalog modelcatalog.Gemini) []core.ModelInfo {
	if catalog.Key == "" {
		return catalog.Local
	}
	models, err := s.modelsCache.Refresh(ctx, catalog.RowsKey(), modelcatalog.FreshFor(s.cfgRef, catalog.RowsKey()), func(ctx context.Context) ([]core.ModelInfo, bool, error) {
		rows, err := catalog.Refresh(ctx)
		return rows, true, err
	})
	s.logListingError(catalog.RowsKey(), err)
	return models
}

func (s *serveServer) logListingError(key string, err error) {
	if err != nil && !errors.Is(err, llm.ErrListModelsUnsupported) {
		s.verboseLog("ListModels(%q) failed: %v", key, err)
	}
}

// cachedModelsProvider returns the provider kept for listing, if there is one.
func (s *serveServer) cachedModelsProvider(name string) (core.Provider, error) {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	select {
	case <-s.shutdownCh:
		return nil, context.Canceled
	default:
	}
	return s.modelsProviders[name], nil
}

func (s *serveServer) getModelsProvider(name string) (core.Provider, string, error) {
	if name == "" {
		name = s.cfgRef.DefaultProvider
	}
	if p, err := s.cachedModelsProvider(name); p != nil || err != nil {
		return p, name, err
	}

	// Listing is discovery, not inference. A restricted provider can be
	// constructed with a permitted model even if its default is blocked.
	var model string
	if err := llm.CheckProviderModelAllowed(s.cfgRef, name, ""); err != nil {
		if allowed := llm.ProviderAllowedModelIDs(s.cfgRef, name); len(allowed) != 0 {
			model = allowed[0]
		}
	}
	// Provider construction resolves credentials in-place, including env and
	// header maps. Do not mutate the config being read by composer searches.
	cfg := runtime.CloneConfig(s.cfgRef)
	if pc, ok := cfg.Providers[name]; ok {
		pc.Env, pc.Headers = maps.Clone(pc.Env), maps.Clone(pc.Headers)
		cfg.Providers[name] = pc
	}
	// Refreshing a login uses the network, so don't hold modelsMu here.
	p, err := llm.NewProviderWithoutLogin(cfg, name, model)
	if err != nil {
		return nil, "", err
	}
	kept, err := s.keepModelsProvider(name, p)
	if kept != p {
		cleanupModelsProvider(p)
	}
	return kept, name, err
}

// keepModelsProvider returns the provider to use: p, or the one that a
// concurrent request kept first.
func (s *serveServer) keepModelsProvider(name string, p core.Provider) (core.Provider, error) {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	select {
	case <-s.shutdownCh:
		return nil, context.Canceled
	default:
	}
	if kept := s.modelsProviders[name]; kept != nil {
		return kept, nil
	}
	if s.modelsProviders == nil {
		s.modelsProviders = make(map[string]core.Provider)
	}
	s.modelsProviders[name] = p
	return p, nil
}

func cleanupModelsProvider(p core.Provider) {
	if cleaner, ok := p.(interface{ CleanupMCP() }); ok {
		cleaner.CleanupMCP()
	}
}

func (s *serveServer) cleanModelProviders() {
	s.modelsMu.Lock()
	for _, p := range s.modelsProviders {
		cleanupModelsProvider(p)
	}
	s.modelsProviders = nil
	s.modelsMu.Unlock()
	s.modelsCache.Clear()
}
