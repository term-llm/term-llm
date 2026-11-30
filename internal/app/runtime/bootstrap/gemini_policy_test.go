package bootstrap_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestNamedGeminiPolicyOverride(t *testing.T) {
	const provider = "gemini-proxy"
	const model = "gemini-4-carbon"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{provider: {
		Type: config.ProviderTypeGemini, Model: model + "-high",
		APIKey: "fixture", BaseURL: server.URL,
		AllowedModels: []string{model + "-high", "future", "literal-high", "gemini-3-flash-preview-low"},
	}}}
	bootstrap.RegisterModelLimits(cfg)
	t.Cleanup(func() { bootstrap.RegisterModelLimits(&config.Config{}) })
	p, err := llm.NewProviderByNameNoRetry(cfg, provider, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model, effort string
		allowed       bool
	}{
		{"", "", true},
		{"", "low", false},
		{model + "-low", "HIGH", true},
		{model + "-high", "low", false},
		{"literal-high", "", true},
		{"literal", "high", false},
		{"future-high", "", false},
		{"gemini-3-flash-preview-thinking", "low", true},
		{"gemini-3-flash-preview-thinking", "high", false},
	} {
		s, err := p.Stream(t.Context(), core.Request{Model: tc.model, ReasoningEffort: tc.effort})
		if s != nil {
			s.Close()
		}
		if (err == nil) != tc.allowed || (err != nil && !strings.Contains(err.Error(), "allowed_models")) {
			t.Errorf("model=%q effort=%q: allowed=%t, err=%v", tc.model, tc.effort, tc.allowed, err)
		}
	}
}
