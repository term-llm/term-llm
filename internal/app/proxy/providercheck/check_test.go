package providercheck

import (
	"strings"
	"testing"
)

func TestCatalogSummaryShapes(t *testing.T) {
	for body, want := range map[string]string{
		`{"models":[{"slug":"gpt-5"},{"name":"models/gemini-2.5-pro"}]}`: "gpt-5,gemini-2.5-pro",
		`{"data":[{"id":"a"}],"has_more":false}`:                         "a",
		`not json`:                                                       "",
	} {
		_, sample := CatalogSummary([]byte(body))
		if got := strings.Join(sample, ","); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

func TestEveryProbeIsRelative(t *testing.T) {
	for _, profile := range []string{"copilot", "chatgpt", "anthropic", "ollama", "openai"} {
		p, ok := ForProfile(profile)
		if !ok || p.Path == "" || strings.HasPrefix(p.Path, "/") {
			t.Errorf("%s: %+v", profile, p)
		}
	}
	if _, ok := ForProfile("chatgpt-backend"); ok {
		t.Error("companion profiles must not be probed")
	}
}
