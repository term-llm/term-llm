package modelcatalog

import (
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestRowsNameClaudeModelsByVersion(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"claude-bin": {}, "openai": {}}}
	models := []core.ModelInfo{
		{ID: "opus", DisplayName: "Opus 5.6"},
		{ID: "claude-opus-5-5", DisplayName: "Opus 5.5", OtherVersion: true, UnavailableReason: "Not supported"},
	}
	byID := func(provider string) map[string]map[string]any {
		rows := map[string]map[string]any{}
		for _, row := range Rows(cfg, provider, models) {
			rows[row["id"].(string)] = row
		}
		return rows
	}
	claude := byID("claude-bin")
	if got := claude["opus"]["display_name"]; got != "Opus 5.6" {
		t.Errorf("alias name = %v", got)
	}
	if got := claude["claude-opus-5-5"]["display_name"]; got != "Opus 5.5" {
		t.Errorf("pinned name = %v", got)
	}
	if got := claude["claude-opus-5-5"]["unavailable_reason"]; got != "Not supported" {
		t.Errorf("unavailable reason = %v", got)
	}
	if _, ok := claude["opus"]["other_version"]; ok || claude["claude-opus-5-5"]["other_version"] != true {
		t.Errorf("other_version = %v/%v, want only the older model marked", claude["opus"]["other_version"], claude["claude-opus-5-5"]["other_version"])
	}
	if got, ok := byID("openai")["opus"]["display_name"]; ok {
		t.Errorf("other provider name = %v, want its ID only", got)
	}
}

func TestClaudeListingsAreReusedForLessTime(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"claude-bin": {}, "work": {Type: config.ProviderTypeClaudeBin}, "openai": {},
	}}
	for _, name := range []string{"claude-bin", "work"} {
		if FreshFor(cfg, name) >= FreshFor(cfg, "openai") {
			t.Errorf("%s is reused for %s, want shorter than %s", name, FreshFor(cfg, name), FreshFor(cfg, "openai"))
		}
	}
}
