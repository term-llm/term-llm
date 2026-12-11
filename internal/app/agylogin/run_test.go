package agylogin

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestLoginProfileRefusesDelegatedIdentity(t *testing.T) {
	no := false
	shared := config.ProviderConfig{Type: config.ProviderTypeAgyBin, ProxyBinding: "https://proxy.example.test/shared"}
	personal := config.ProviderConfig{Type: config.ProviderTypeAgyBin}
	disabled := config.ProviderConfig{Type: config.ProviderTypeAgyBin, Enabled: &no}
	for _, tc := range []struct {
		name, active, profile string
		providers             map[string]config.ProviderConfig
		want                  string
	}{
		{"implicit personal", "", "", nil, ""},
		{"canonical bound", "", "", map[string]config.ProviderConfig{"agy-bin": shared}, "proxy operator"},
		{"active bound", "work", "", map[string]config.ProviderConfig{"work": shared, "agy-bin": personal}, "proxy operator"},
		{"only bound alias", "grok", "", map[string]config.ProviderConfig{"work": shared}, "proxy operator"},
		{"disabled canonical with bound alias", "grok", "", map[string]config.ProviderConfig{"agy-bin": disabled, "work": shared}, `profile "work"`},
		{"disabled canonical with personal and bound aliases", "grok", "", map[string]config.ProviderConfig{"agy-bin": disabled, "a-work": shared, "z-local": personal}, ""},
		{"multiple bound aliases deterministic", "grok", "", map[string]config.ProviderConfig{"z-work": shared, "a-work": shared}, `profile "a-work"`},
		{"explicit bound", "agy-bin", "work", map[string]config.ProviderConfig{"work": shared}, "proxy operator"},
		{"explicit personal", "work", "local", map[string]config.ProviderConfig{"work": shared, "local": personal}, ""},
		{"wrong provider", "", "grok", nil, "not an agy-bin profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLoginProfile(&config.Config{DefaultProvider: tc.active, Providers: tc.providers}, tc.profile)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("login profile: %v", err)
			}
		})
	}
}
