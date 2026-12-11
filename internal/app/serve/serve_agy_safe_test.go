package serve

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestOfferedProvidersNamedSafeAgyBeforeCredentialWarmup(t *testing.T) {
	clearProviderCredentialEnv(t)
	yes := true
	srv := &serveServer{cfgRef: &config.Config{ProviderDiscovery: config.ProviderDiscoveryAuto, Providers: map[string]config.ProviderConfig{
		"safe-agy": {Type: config.ProviderTypeAgyBin, Safe: &yes, Model: "gemini-4-neon"},
	}}}
	// No UI and no Warm: the cache has no Config. Only cfgRef supplies policy.
	srv.providerCreds.Detect = func(name string) bool {
		if name == "agy-bin" {
			t.Fatal("safe server picker probed legacy agy credentials")
		}
		return false
	}
	names := providerNames(t, srv)
	if !slices.Contains(names, "safe-agy") || slices.Contains(names, "agy-bin") {
		t.Fatalf("offered providers: %v", names)
	}
}
