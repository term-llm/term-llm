package factory

import (
	"runtime"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestAgyACPDispatchAndForeignState(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TERM_LLM_CLI_WIRE_TRACE", "")
	yes, no := true, false
	for _, cfg := range []*config.ProviderConfig{nil, {}, {Safe: &yes}, {Safe: &no}} {
		p, err := NewAgyProvider(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.ImportProviderState([]byte(`{"format":2,"agy_home":"legacy","conversation_id":"old"}`)); err != nil {
			t.Fatal(err)
		}
		if _, ok := p.ExportProviderState(); ok {
			t.Fatal("resumed legacy state")
		}
	}
	const root = "https://factory.example.invalid/shared-agy"
	configs := func(root string) []config.ProviderConfig {
		env := map[string]string{"TERM_LLM_AGY_PROXY_ROOT": root}
		return []config.ProviderConfig{{Env: env}, {ProxyBinding: root}, {Env: env, ProxyBinding: root, Safe: &yes}, {Env: env, Safe: &no}}
	}
	for _, pc := range append(configs(root+"/unregistered"), config.ProviderConfig{Env: map[string]string{"TERM_LLM_AGY_PROXY_ROOT": " "}}) {
		if _, err := NewAgyProvider(&pc); err == nil || !strings.Contains(err.Error(), "no direct fallback") {
			t.Fatalf("unregistered binding: %v", err)
		}
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("bound workers require macOS or Linux")
	}
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: "sk-tlp-test-agy-acp"}}); err != nil {
		t.Fatal(err)
	}
	for _, pc := range configs(root) {
		p, err := NewAgyProvider(&pc)
		if err != nil || !strings.Contains(p.Name(), "credential proxy") {
			t.Fatalf("expected bound ACP: %v", err)
		}
	}
	if _, err := NewAgyProvider(&config.ProviderConfig{ProxyBinding: root + "/different", Env: map[string]string{"TERM_LLM_AGY_PROXY_ROOT": root}}); err == nil {
		t.Fatal("conflicting bindings accepted")
	}
	if _, err := NewAgyProviderFor("agy-team", &config.ProviderConfig{Type: config.ProviderTypeAgyBin, Headers: map[string]string{"x-test": "1"}}); err == nil || !strings.Contains(err.Error(), `provider "agy-team"`) {
		t.Fatalf("alias compatibility error did not name agy-team: %v", err)
	}
}
