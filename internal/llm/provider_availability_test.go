package llm

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, spec := range config.BuiltinProviders() {
		for _, v := range spec.EnablingEnv() {
			t.Setenv(v, "")
		}
	}
}

func TestProviderConfiguredVia(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("XAI_API_KEY", "xai-test")
	t.Setenv("VLLM_API_KEY", "vllm-test") // no default endpoint: not enough for vllm
	t.Setenv("AWS_PROFILE", "work")       // generic AWS state: not enough for bedrock

	enabled, disabled := true, false
	cfg := &config.Config{
		DefaultProvider: "zen",
		Providers: map[string]config.ProviderConfig{
			"openai":    {Model: "gpt-5"},
			"anthropic": {Model: "claude-sonnet-4-6", FromDefaults: true},
			"copilot":   {Enabled: &disabled},
			"corp-llm":  {Type: config.ProviderTypeOpenAICompat},
			"old-llm":   {Type: config.ProviderTypeOpenAICompat, Enabled: &disabled},
			"gemini":    {Enabled: &enabled},
		},
	}
	loggedIn := func(name string) bool { return name == "claude-bin" || name == "copilot" }

	for name, want := range map[string]string{
		"openai":     config.ConfiguredViaConfig,
		"gemini":     config.ConfiguredViaConfig,
		"corp-llm":   config.ConfiguredViaConfig,
		"zen":        config.ConfiguredViaDefault,
		"xai":        config.ConfiguredViaEnv,
		"claude-bin": config.ConfiguredViaLogin,
		"anthropic":  "", // only schema defaults
		"copilot":    "", // signed in but disabled
		"old-llm":    "",
		"vllm":       "",
		"bedrock":    "",
		"grok":       "",
		"unknown":    "",
	} {
		if got := cfg.ProviderConfiguredVia(name, loggedIn); got != want {
			t.Errorf("ProviderConfiguredVia(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestProviderCompletionsOmitGatedProxyBindings(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "cursor-bin",
		Providers: map[string]config.ProviderConfig{
			"cursor-bin": {ProxyBinding: "gated:unsupported delegation"},
			"openai":     {ProxyBinding: "https://proxy.example.test/openai"},
		},
	}
	for _, prefix := range []string{"cursor", "cursor-bin:"} {
		if got := GetProviderCompletions(prefix, false, cfg); len(got) != 0 {
			t.Errorf("completion for %q = %v, want none", prefix, got)
		}
	}
	if !ProviderSelectable(cfg, "openai") {
		t.Fatal("advertised proxy route should still be selectable")
	}
}

func TestProviderCredentialCache_ReusesProbesUntilTTL(t *testing.T) {
	now := time.Unix(1_000, 0)
	calls := 0
	signedIn := false
	cache := ProviderCredentialCache{
		Now: func() time.Time { return now },
		Detect: func(name string) bool {
			if name == "chatgpt" {
				calls++
			}
			return name == "chatgpt" && signedIn
		},
	}

	if cache.Has("chatgpt") {
		t.Fatal("chatgpt reported signed in before login")
	}
	signedIn = true
	if cache.Has("chatgpt") || calls != 1 {
		t.Fatalf("cache refreshed early: calls = %d", calls)
	}
	now = now.Add(ProviderCredentialCacheTTL)
	if !cache.Has("chatgpt") || calls != 2 {
		t.Fatalf("cache did not refresh after TTL: calls = %d", calls)
	}
}

func TestCredentialCacheDoesNotProbeAgyIncidentally(t *testing.T) {
	calls := map[string]int{}
	cache := ProviderCredentialCache{Detect: func(name string) bool { calls[name]++; return true }}
	if !cache.Has("chatgpt") {
		t.Fatal("missing probe")
	}
	if calls["agy-bin"] != 0 {
		t.Fatal("other provider lookup inspected agy credentials")
	}
}

func TestAgyAvailabilityUsesBindingOrPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	binary := "agy"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, binary), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	root := "https://availability.example.test/agy"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: "sk-tlp-available"}}); err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	for _, tc := range []struct {
		pc   config.ProviderConfig
		want bool
	}{
		{config.ProviderConfig{}, true},
		{config.ProviderConfig{Safe: &no}, true},
		{config.ProviderConfig{Safe: &yes, ProxyBinding: root}, true},
		{config.ProviderConfig{Env: map[string]string{"TERM_LLM_AGY_PROXY_ROOT": root}}, true},
		{config.ProviderConfig{ProxyBinding: root + "/sub"}, false},
		{config.ProviderConfig{Enabled: &no}, false},
	} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"agy-bin": tc.pc}}
		var cache ProviderCredentialCache
		if got := cache.HasForConfig(cfg, "agy-bin"); got != tc.want || ProviderHasLocalCredentialsForConfig(cfg, "agy-bin") != tc.want {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
	// A defaults-only canonical agy-bin entry alongside a declared named alias
	// must not offer a duplicate implicit personal provider.
	defaultsCfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"agy-bin": {FromDefaults: true},
		"shared":  {Type: config.ProviderTypeAgyBin, ProxyBinding: root},
	}}
	if ProviderHasLocalCredentialsForConfig(defaultsCfg, "agy-bin") || !ProviderHasLocalCredentialsForConfig(defaultsCfg, "shared") {
		t.Fatal("defaults-only agy-bin was not suppressed when a named alias is declared")
	}
	t.Setenv("PATH", t.TempDir())
	if ProviderHasLocalCredentials("agy-bin") || !ProviderHasLocalCredentialsForConfig(&config.Config{Providers: map[string]config.ProviderConfig{"shared": {Type: config.ProviderTypeAgyBin, ProxyBinding: root}}}, "shared") {
		t.Fatal("bound availability should depend on registration, personal on PATH")
	}
}

func TestCredentialWarmSkipsDisabledProviders(t *testing.T) {
	no := false
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"agy-bin": {Enabled: &no}, "copilot": {Enabled: &no}}}
	builtins := config.GetBuiltInProviderNames()
	last := builtins[len(builtins)-1] // Wait for warmup to reach the last enabled entry.
	if cfg.ProviderDisabled(last) {
		t.Fatalf("warmup sentinel %s is disabled", last)
	}
	probed := make(chan string, len(builtins))
	warm := ProviderCredentialCache{Detect: func(name string) bool {
		probed <- name
		return true
	}}
	warm.Warm(cfg)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case name := <-probed:
			if cfg.ProviderDisabled(name) {
				t.Errorf("Warm probed disabled built-in %s", name)
			}
			if name == last {
				return
			}
		case <-deadline:
			t.Fatal("Warm did not finish probing enabled built-ins")
		}
	}
}
