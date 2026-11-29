package clibin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	vibeBinModelCacheKey = "vibe-bin"
	// vibeRefreshAttemptKey records the last completion-driven listing so a
	// failing or slow vibe-acp is not respawned on every tab press.
	vibeRefreshAttemptKey = "vibe-bin-refresh-attempt"
	// vibeRefreshRetryInterval spaces out completion-driven listing attempts.
	vibeRefreshRetryInterval = 10 * time.Minute
	// vibeModelIDMaxLen bounds model IDs accepted from vibe-acp.
	vibeModelIDMaxLen = 128
)

// vibeModelChoice is one selectable value of the "model" config option.
type vibeModelChoice struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

// vibeModelOption is the "model" entry of the config options Vibe returns in
// session/new and session/load responses; its choices are the account's live
// model catalog.
type vibeModelOption struct {
	ID           string            `json:"id"`
	CurrentValue string            `json:"currentValue"`
	Options      []vibeModelChoice `json:"options"`
}

// parseVibeModelOptions extracts the "model" entry from session configOptions.
func parseVibeModelOptions(raw json.RawMessage) (vibeModelOption, bool) {
	if len(raw) == 0 {
		return vibeModelOption{}, false
	}
	var options []vibeModelOption
	if err := json.Unmarshal(raw, &options); err != nil {
		return vibeModelOption{}, false
	}
	for _, option := range options {
		if option.ID == "model" {
			return option, true
		}
	}
	return vibeModelOption{}, false
}

// ListModels asks vibe-acp for the account's live model catalog: it performs
// only the ACP handshake (initialize + session/new) and reads the "model"
// config option's choices from the session response, then stops the process
// without sending a prompt. The result is saved in term-llm's shared model
// cache. The curated vibeBinModels list in internal/llm remains as the offline
// fallback.
func (p *VibeBinProvider) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	process, err := p.startVibeACPProcess(ctx, false, "", cliMCPEndpoint{}, "")
	if err != nil {
		return nil, err
	}
	defer process.stop()
	models, err := vibeListedModels(process.configOptions)
	if err != nil {
		return nil, fmt.Errorf("list Vibe models: %w", err)
	}
	RefreshVibeBinCacheSync(models)
	return models, nil
}

// vibeListedModels converts the "model" config option into term-llm model
// infos, dropping invalid or duplicate aliases.
func vibeListedModels(raw json.RawMessage) ([]core.ModelInfo, error) {
	option, ok := parseVibeModelOptions(raw)
	if !ok {
		return nil, fmt.Errorf("vibe-acp session did not report a model catalog")
	}
	models := make([]core.ModelInfo, 0, len(option.Options))
	seen := make(map[string]bool, len(option.Options))
	for _, choice := range option.Options {
		id := strings.TrimSpace(choice.Value)
		if !validVibeModelID(id) || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, core.ModelInfo{ID: id, DisplayName: strings.TrimSpace(choice.Name), OwnedBy: "mistral", InputPrice: -1, OutputPrice: -1})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("vibe-acp reported an empty model catalog")
	}
	return models, nil
}

// validVibeModelID rejects IDs that could corrupt completion output or the
// cache: empty, overlong, or containing whitespace or control characters.
func validVibeModelID(id string) bool {
	if id == "" || len(id) > vibeModelIDMaxLen {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// RefreshVibeBinModelsIfStale refreshes the on-disk model catalog when it is
// missing or older than the shared model-cache TTL, attempting at most once
// per retry interval so failures do not stall every completion. A failed
// refresh leaves any stale cache available as a completion fallback.
func RefreshVibeBinModelsIfStale(ctx context.Context, model string, env map[string]string) error {
	cached, err := cache.ReadModelCache(vibeBinModelCacheKey)
	if err == nil && cache.IsCacheValid(cached) && (len(cached.ModelInfos) > 0 || len(cached.Models) > 0) {
		return nil
	}
	if attempt, err := cache.ReadModelCache(vibeRefreshAttemptKey); err == nil && time.Since(attempt.FetchedAt) < vibeRefreshRetryInterval {
		return nil
	}
	_ = cache.WriteModelCache(vibeRefreshAttemptKey, nil)
	_, err = NewVibeBinProvider(model, env).ListModels(ctx)
	return err
}

// GetCachedVibeBinModels returns the last live model list fetched from
// vibe-acp. It never spawns vibe-acp, so it is safe for shell completion and
// provider pickers. Run `term-llm models --provider vibe-bin` to refresh it.
func GetCachedVibeBinModels() []string {
	models := GetCachedVibeBinModelInfos()
	ids := make([]string, 0, len(models))
	for _, m := range models {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// GetCachedVibeBinModelInfos returns cached live Vibe model metadata. Stale
// entries are still returned because they are preferable to the curated
// fallback.
func GetCachedVibeBinModelInfos() []core.ModelInfo {
	cached, err := cache.ReadModelCache(vibeBinModelCacheKey)
	if err != nil || cached == nil || (len(cached.ModelInfos) == 0 && len(cached.Models) == 0) {
		return nil
	}
	return modelInfosFromCache(cached)
}

// RefreshVibeBinCacheSync stores a freshly fetched Vibe model list for
// completions and offline provider/model pickers.
func RefreshVibeBinCacheSync(models []core.ModelInfo) {
	if len(models) == 0 {
		return
	}
	_ = cache.WriteModelInfoCache(vibeBinModelCacheKey, modelInfosToCache(models))
}
