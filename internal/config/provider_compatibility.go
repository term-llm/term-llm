package config

import (
	"fmt"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// ValidateProviderCompatibility rejects ambiguous legacy fields that a native
// provider would otherwise ignore silently.
func ValidateProviderCompatibility(name string, cfg *ProviderConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Safe != nil && InferProviderType(name, cfg.Type) != ProviderTypeAgyBin {
		return fmt.Errorf("provider %q: safe is only supported for agy-bin", name)
	}
	if cfg.Safe != nil && !*cfg.Safe {
		warnLegacyAgy.Do(func() {
			runtimeoutput.Warn("agy-bin: safe: false is deprecated and ignored; legacy mode was removed and ACP is used")
		})
	}
	if InferProviderType(name, cfg.Type) == ProviderTypeGrok && (strings.TrimSpace(cfg.APIKey) != "" || strings.TrimSpace(cfg.ResolvedAPIKey) != "" || strings.TrimSpace(cfg.URL) != "" || (strings.TrimSpace(cfg.BaseURL) != "" && cfg.Type != ProviderTypeGrok)) {
		return fmt.Errorf("provider %q now selects Grok subscription OAuth and cannot use api_key/url or a legacy implicit base_url; set explicit type: grok to override the subscription API; set explicit type: xai for the public xAI API or type: openai_compatible for a custom endpoint", name)
	}
	if len(cfg.Headers) > 0 {
		spec, ok := providerspec.ByType(InferProviderType(name, cfg.Type))
		if !ok || spec.HeaderPolicy != providerspec.HeaderPolicyHTTP {
			return fmt.Errorf("provider %q: headers is only supported for providers with a term-llm HTTP transport", name)
		}
	}
	return nil
}

var warnLegacyAgy sync.Once

// AgyProxyRoot returns the route selected in provider config, never an ambient
// environment override. A partial or conflicting binding must not select the
// personal login. The caller still has to resolve the exact registered root.
func (cfg *ProviderConfig) AgyProxyRoot() (string, error) {
	if cfg == nil {
		return "", nil
	}
	if cfg.proxyRouteMissing {
		return "", fmt.Errorf("agy-bin proxy route unavailable (no direct fallback)")
	}
	profile, _ := proxyprofile.ForProvider(ProviderTypeAgyBin)
	root := strings.TrimSpace(cfg.ProxyBinding)
	if cfg.ProxyBinding != "" && root == "" {
		return "", fmt.Errorf("empty agy-bin proxy binding (no direct fallback)")
	}
	for k, v := range cfg.Env {
		if !strings.EqualFold(k, profile.CLIRootEnv) {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("empty agy-bin proxy binding (no direct fallback)")
		}
		if root != "" && !proxyclient.SameRoot(root, v) {
			return "", fmt.Errorf("conflicting agy-bin proxy bindings (no direct fallback)")
		}
		root = v
	}
	if cfg.Proxy != nil && root == "" {
		return "", fmt.Errorf("agy-bin proxy binding is missing (no direct fallback)")
	}
	return root, nil
}
