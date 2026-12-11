package agyacp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const ModelCacheKey = "agy-bin-safe"

func (p *Provider) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	cmd, err := p.auxiliaryCommand(ctx, "models")
	if err != nil {
		return nil, p.redactError(err)
	}
	p.useAccountHome(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, p.redactError(fmt.Errorf("list agy models: %w", err))
	}
	models := parseModels(string(out))
	if len(models) == 0 {
		return nil, fmt.Errorf("agy returned no models")
	}
	// Shared-login catalogs are scoped to their bound store, never the personal cache.
	cached := make([]cache.CachedModel, 0, len(models))
	for _, model := range models {
		cached = append(cached, cache.CachedModel{ID: model.ID, DisplayName: model.DisplayName, ReasoningEfforts: model.ReasoningEfforts})
	}
	_ = cache.WriteModelInfoCache(p.CatalogCacheKey(), cached)
	return models, nil
}

// BoundModelCacheKey scopes a shared-login catalog to one bound ACP store,
// whose path already identifies the proxy route and caller.
func BoundModelCacheKey(storeRoot string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(storeRoot)))
	return fmt.Sprintf("%s-bound-%x", ModelCacheKey, sum[:12])
}

// CatalogCacheKey is the model cache key for this provider's account.
func (p *Provider) CatalogCacheKey() string {
	if p.route == nil {
		return ModelCacheKey
	}
	return BoundModelCacheKey(p.root)
}
func parseModels(output string) []core.ModelInfo {
	var models []core.ModelInfo
	index := map[string]int{}
	for _, line := range strings.Split(output, "\n") {
		id, name, tab := strings.Cut(strings.TrimSpace(line), "\t")
		if !tab || strings.TrimSpace(id) == "" || strings.ContainsAny(id, " \t") || strings.EqualFold(id, "model") || strings.EqualFold(id, "id") || strings.EqualFold(id, "model_id") {
			continue
		}
		base, effort := parseEffort(id)
		name = strings.TrimSpace(name)
		if effort != "" {
			suffix := " (" + effort + ")"
			if len(name) >= len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix) {
				name = strings.TrimSpace(name[:len(name)-len(suffix)])
			}
		}
		at, ok := index[base]
		if !ok {
			at = len(models)
			index[base] = at
			models = append(models, core.ModelInfo{ID: base, DisplayName: name})
		}
		if effort != "" && !slices.Contains(models[at].ReasoningEfforts, effort) {
			models[at].ReasoningEfforts = append(models[at].ReasoningEfforts, effort)
		}
	}
	for i := range models {
		sortEfforts(models[i].ReasoningEfforts)
	}
	return models
}

var effortOrder = map[string]int{
	"minimal": 0,
	"low":     1,
	"medium":  2,
	"high":    3,
	"xhigh":   4,
	"max":     5,
}

func sortEfforts(efforts []string) {
	slices.SortStableFunc(efforts, func(a, b string) int {
		ra, oka := effortOrder[a]
		rb, okb := effortOrder[b]
		switch {
		case oka && okb:
			return ra - rb
		case oka:
			return -1
		case okb:
			return 1
		default:
			return strings.Compare(a, b)
		}
	})
}

// IsModelShorthand reports whether selector needs the account's live catalog.
func IsModelShorthand(selector string) bool {
	family, _ := parseEffort(selector)
	return strings.EqualFold(family, "opus") || strings.EqualFold(family, "sonnet")
}

func (p *Provider) ResolveModelShorthand(ctx context.Context, selector string) (string, error) {
	if !IsModelShorthand(selector) {
		return selector, nil
	}
	models, err := p.ListModels(ctx)
	if err != nil {
		return "", err
	}
	family, effort := parseEffort(selector)
	family = strings.ToLower(family)
	var matches []core.ModelInfo
	for _, model := range models {
		if strings.HasPrefix(model.ID, "claude-"+family+"-") {
			matches = append(matches, model)
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("Antigravity shorthand %q matched %d models; use an exact model ID", selector, len(matches))
	}
	efforts := matches[0].ReasoningEfforts
	if effort == "" {
		switch {
		case len(efforts) == 0:
			return matches[0].ID, nil
		case slices.Contains(efforts, "medium"):
			effort = "medium"
		case len(efforts) == 1:
			effort = efforts[0]
		default:
			return "", fmt.Errorf("%s has no medium effort; choose one of %s", matches[0].ID, strings.Join(efforts, ", "))
		}
	}
	if !slices.Contains(efforts, effort) {
		return "", fmt.Errorf("model %s does not support effort %s", matches[0].ID, effort)
	}
	return matches[0].ID + "-" + effort, nil
}

// CachedModels never consults the legacy/intercepted catalog.
func CachedModels() []core.ModelInfo {
	return CachedModelsForKey(ModelCacheKey)
}

// CachedModelsForKey reads one account's catalog without spawning agy.
func CachedModelsForKey(key string) []core.ModelInfo {
	stored, err := cache.ReadModelCache(key)
	if err != nil {
		return nil
	}
	var result []core.ModelInfo
	for _, model := range stored.ModelInfos {
		result = append(result, core.ModelInfo{ID: model.ID, DisplayName: model.DisplayName, ReasoningEfforts: model.ReasoningEfforts})
	}
	return result
}
