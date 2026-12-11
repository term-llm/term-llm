package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func TestAgySafeCompatibilityAndProxyMerge(t *testing.T) {
	yes, no := true, false
	for _, safe := range []*bool{&yes, &no} {
		if err := ValidateProviderCompatibility("work", &ProviderConfig{Type: ProviderTypeAgyBin, Safe: safe}); err != nil {
			t.Fatal(err)
		}
		if err := ValidateProviderCompatibility("work", &ProviderConfig{Type: ProviderTypeClaudeBin, Safe: safe}); err == nil {
			t.Fatal("safe accepted on claude-bin")
		}
	}
	for _, safe := range []*bool{nil, &yes, &no} {
		pc := ProviderConfig{Type: ProviderTypeAgyBin, Safe: safe}
		mergeDiscoveredProtocolFields(&pc, proxyprofile.ClientProviderConfig{}, func(string, bool) bool { return false })
		if pc.Safe != safe {
			t.Fatal("discovery changed local safe mode")
		}
	}
	pc := ProviderConfig{Type: ProviderTypeAgyBin, Safe: &yes, ProxyBinding: "https://proxy.example/work"}
	for _, err := range []error{ValidateProviderCompatibility("work", &pc), pc.ResolveCredentials("work"), pc.ResolveForInference()} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemovedAgyModeWarnsOnlyOnce(t *testing.T) {
	warnLegacyAgy = sync.Once{}
	log := t.TempDir()
	closeLog, err := runtimeoutput.Start(log)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	for _, value := range []bool{true, false, false} {
		if err := ValidateProviderCompatibility("agy-bin", &ProviderConfig{Safe: &value}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(log, "tui.log"))
	if err != nil || strings.Count(string(data), "legacy mode was removed and ACP is used") != 1 {
		t.Fatalf("warnings: %s (%v)", data, err)
	}
}

func TestAgySafeConfigLoadsOptInAndNilDefault(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := GetConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data := `providers:
  agy-bin:
    safe: true
  legacy:
    type: agy-bin
    safe: false
  omitted:
    type: agy-bin
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if value := cfg.Providers["agy-bin"].Safe; value == nil || !*value {
		t.Fatal("opt-in not loaded")
	}
	if value := cfg.Providers["legacy"].Safe; value == nil || *value {
		t.Fatal("explicit false not loaded")
	}
	omitted := cfg.Providers["omitted"]
	if omitted.Safe != nil {
		t.Fatal("nil default changed")
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load()
	if err != nil {
		t.Fatalf("reload after Save: %v", err)
	}
	if value := reloaded.Providers["legacy"].Safe; value == nil || *value {
		t.Fatal("Save lost explicit safe: false")
	}
	if value := reloaded.Providers["agy-bin"].Safe; value == nil || !*value {
		t.Fatal("Save lost explicit safe: true")
	}
	if reloaded.Providers["omitted"].Safe != nil {
		t.Fatal("Save materialized nil safe")
	}
}
