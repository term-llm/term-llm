package llm

import (
	"context"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/config"
)

// GeminiDiscoveryTarget returns the selected native provider's config unchanged.
// Explicit model lists are authoritative and never need a live catalog.
func GeminiDiscoveryTarget(cfg *config.Config, name string) (config.ProviderConfig, bool) {
	var pc config.ProviderConfig
	if cfg != nil {
		pc = cfg.Providers[name]
	}
	return pc, config.InferProviderType(name, pc.Type) == config.ProviderTypeGemini && len(pc.Models) == 0 && ProviderSelectable(cfg, name)
}

// GeminiPickerRefresh snapshots the configured routes before the picker starts
// background work. A nil result means there is nothing to refresh.
func GeminiPickerRefresh(cfg *config.Config) func(context.Context) {
	// A cold route can be configured without having any visible model rows.
	var targets []config.ProviderConfig
	for _, name := range GetProviderNames(cfg) {
		if pc, ok := GeminiDiscoveryTarget(cfg, name); ok && cfg.ProviderConfiguredVia(name, nil) != "" {
			targets = append(targets, pc)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	return func(parent context.Context) {
		ctx, cancel := context.WithTimeout(parent, 3*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, pc := range targets {
			wg.Go(func() { _ = RefreshGeminiModelsIfStale(ctx, pc) })
		}
		wg.Wait()
	}
}
