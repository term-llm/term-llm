package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp/agybound"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestSafeCompletionRefreshUsesSeparateOfficialCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TERM_LLM_AGY_PROXY_ROOT", "")
	t.Setenv("TERM_LLM_CLI_WIRE_TRACE", "")
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$TERM_LLM_SAFE_COMPLETION_LOG\"\n[ \"$1\" = models ] || exit 23\nprintf 'safe-catalog-high\\tSafe Catalog (High)\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM_LLM_SAFE_COMPLETION_LOG", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"safe-work": {Type: config.ProviderTypeAgyBin}}}
	refreshAgyBinCompletionCache("safe-work:", cfg)
	args, err := os.ReadFile(log)
	if err != nil || strings.TrimSpace(string(args)) != "models" {
		t.Fatalf("%s %v", args, err)
	}
	// Built-in agy-bin with nil config also defaults to safe refresh.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(os.Getenv("XDG_CACHE_HOME"))
	refreshAgyBinCompletionCache("agy-bin:", nil)
	args, err = os.ReadFile(log)
	if err != nil || strings.TrimSpace(string(args)) != "models" {
		t.Fatalf("nil-config agy-bin safe refresh: %s %v", args, err)
	}
	if _, err := cache.ReadModelCache("agy-bin"); err == nil {
		t.Fatal("legacy cache contaminated")
	}
	if _, err := cache.ReadModelCache(agyacp.ModelCacheKey); err != nil {
		t.Fatal(err)
	}
	ids := llm.ModelIDsForConfiguredProvider(cfg, "safe-work")
	if len(ids) != 1 || ids[0] != "safe-catalog" {
		t.Fatalf("safe picker IDs=%v", ids)
	}
	cfg.Providers["bound"] = config.ProviderConfig{Type: config.ProviderTypeAgyBin, ProxyBinding: "https://unregistered.example.test/agy", Model: "operator-default"}
	if ids := llm.ModelIDsForConfiguredProvider(cfg, "bound"); len(ids) != 1 || ids[0] != "operator-default" {
		t.Fatalf("bound picker offered personal models: %v", ids)
	}
}

// A registered shared-login binding completes from its own scoped catalog,
// never the personal one, and never from nothing.
func TestBoundAgyCompletionUsesScopedCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := "https://agy-completion.example.test/team"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: "sk-tlp-completion-fixture"}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteModelInfoCache(agyacp.ModelCacheKey, []cache.CachedModel{{ID: "personal-only"}}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"agy-bin": {
		Type: config.ProviderTypeAgyBin, ProxyBinding: root, Env: map[string]string{"TERM_LLM_AGY_PROXY_ROOT": root},
	}}}
	store, err := agybound.StoreRoot(root)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		if err == nil || !strings.Contains(err.Error(), "no direct fallback") {
			t.Fatalf("expected unsupported-platform bound store error, got %q, %v", store, err)
		}
		if completions := llm.GetProviderCompletions("agy-bin:", false, cfg); slices.Contains(completions, "agy-bin:personal-only") {
			t.Fatalf("unsupported platform bound completion leaked personal catalog: %v", completions)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteModelInfoCache(agyacp.BoundModelCacheKey(store), []cache.CachedModel{{ID: "gemini-4-neon", ReasoningEfforts: []string{"high"}}}); err != nil {
		t.Fatal(err)
	}
	completions := llm.GetProviderCompletions("agy-bin:", false, cfg)
	if !slices.Contains(completions, "agy-bin:gemini-4-neon") || slices.Contains(completions, "agy-bin:personal-only") {
		t.Fatalf("bound completions=%v", completions)
	}
}

func TestProviderFlagCompletionConfigErrorSkipsAgyPersonalRefresh(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// Write a broken config so loadConfig() fails (for example an unreachable
	// proxy discovery endpoint or syntax error). Completion must not fall back
	// to refreshing the personal agy catalog.
	termDir := filepath.Join(cfgDir, "term-llm")
	if err := os.MkdirAll(termDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(termDir, "config.yaml"), []byte("proxy:\n  url: https://127.0.0.1:1\n  token: sk-tlp-0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := refreshAgyBinModelsForCompletion
	t.Cleanup(func() { refreshAgyBinModelsForCompletion = old })
	refreshAgyBinModelsForCompletion = func(context.Context, config.ProviderConfig) error {
		t.Fatal("config load failure triggered a personal agy completion refresh")
		return nil
	}
	_, _ = ProviderFlagCompletion(nil, nil, "agy-bin:")
}
