package chat

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

func TestNamedSafeAgyPickerAndMentionsUseCurrentConfig(t *testing.T) {
	oldHook := providerHasLocalCredentials
	providerHasLocalCredentials = nil // Exercise production default, preserving the override hook.
	cache := &llm.DefaultProviderCredentials
	oldDetect, oldNow, oldCfg := cache.Detect, cache.Now, cache.Config
	t.Cleanup(func() {
		providerHasLocalCredentials = oldHook
		cache.Detect, cache.Now, cache.Config = oldDetect, oldNow, oldCfg
	})
	cache.Config = nil
	now := time.Now().Add(100 * 365 * 24 * time.Hour)
	cache.Now = func() time.Time { now = now.Add(time.Minute); return now }
	cache.Detect = func(name string) bool {
		if name == "agy-bin" {
			t.Fatal("safe TUI picker probed legacy agy credentials")
		}
		return false
	}
	yes := true
	cfg := &config.Config{ProviderDiscovery: config.ProviderDiscoveryAuto, Providers: map[string]config.ProviderConfig{
		"safe-agy": {Type: config.ProviderTypeAgyBin, Safe: &yes, Model: "gemini-4-neon"},
	}}
	found := false
	for _, provider := range GetAvailableProviders(cfg) {
		if provider.Name == "agy-bin" {
			t.Fatal("unconfigured legacy agy offered")
		}
		found = found || provider.Name == "safe-agy"
	}
	if !found {
		t.Fatal("safe profile absent from picker")
	}
	m := &Model{config: cfg, providerKey: "safe-agy"}
	found = false
	for _, provider := range m.modelMentionCatalog() {
		if provider.ID == "agy-bin" {
			t.Fatal("legacy agy offered in mentions")
		}
		found = found || provider.ID == "safe-agy"
	}
	if !found {
		t.Fatal("safe profile absent from mentions")
	}
}
