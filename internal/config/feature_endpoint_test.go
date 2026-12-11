package config

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestResolveFeatureEndpointHeaderScopes(t *testing.T) {
	const base = "https://gateway.test/api"
	bad := "$(printf private-command-output >&2; exit 1)"
	cfg := Config{Providers: map[string]ProviderConfig{
		"gemini": {BaseURL: base, Headers: map[string]string{"X-Tenant": "inherited", "X-Remove": bad}},
	}}
	e, err := cfg.ResolveFeatureEndpoint("gemini", "image.gemini.base_url", base+"/", "https://fallback.test", map[string]string{"x-tenant": "override", "x-remove": ""})
	if err != nil || e.BaseURL != base || len(e.Headers) != 1 || e.Headers["X-Tenant"] != "override" {
		t.Fatalf("same-root feature override: %+v, %v", e, err)
	}
	e, err = cfg.ResolveFeatureEndpoint("gemini", "image.gemini.base_url", "https://gateway.test/other", "", map[string]string{"X-Feature": "present"})
	if err != nil || len(e.Headers) != 1 || e.Headers["X-Feature"] != "present" {
		t.Fatalf("different-root feature inherited private settings: %+v, %v", e, err)
	}
	_, err = cfg.ResolveFeatureEndpoint("gemini", "image.gemini.base_url", "", "", nil)
	if err == nil || !strings.Contains(err.Error(), "headers.X-Remove") || strings.Contains(err.Error(), "private-command-output") {
		t.Fatalf("expected redacted header error, got %v", err)
	}
}

func TestOpenAIFeatureCanSuppressInheritedPlatformHeader(t *testing.T) {
	t.Setenv("OPENAI_ORG_ID", "environment-org")
	cfg := &Config{Providers: map[string]ProviderConfig{
		"openai": {Headers: map[string]string{"OpenAI-Organization": "configured-org"}},
	}}
	t.Setenv("FEATURE_ORG_OVERRIDE", "")
	for _, blank := range []string{"", "${FEATURE_ORG_OVERRIDE}"} {
		result, err := cfg.OpenAIEndpointForFeature("image.openai.base_url", "", map[string]string{"openai-organization": blank})
		if err != nil || result.Headers["OpenAI-Organization"] != "" {
			t.Fatalf("platform default overrode explicit removal: %v", err)
		}
	}
}

func TestDelegatedFeatureDoesNotResolveLocalHeaders(t *testing.T) {
	const base = "https://delegate-feature-headers.test/openai"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: base, Token: "proxy-token"}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_ORG_ID", "local-organization")
	e, err := (&Config{}).OpenAIEndpointForFeature("image.openai.base_url", base, map[string]string{"X-Private": "$(exit 1)"})
	if err != nil || e.BaseURL != base || len(e.Headers) != 0 {
		t.Fatalf("delegated feature resolved local settings: %+v, %v", e, err)
	}
}

func TestInferenceSkipsManagedHeaderCredentials(t *testing.T) {
	pc := ProviderConfig{Type: ProviderTypeGemini, Headers: map[string]string{"x-goog-api-key": "$(exit 1)", "X-Gateway-Key": "test"}}
	if err := pc.ResolveForInference(); err != nil || len(pc.Headers) != 1 || pc.Headers["X-Gateway-Key"] != "test" {
		t.Fatalf("managed header was resolved or gateway header was omitted: %v", err)
	}
}

func TestInferenceResolvesHeaderSnapshotWithoutMutatingInput(t *testing.T) {
	t.Setenv("PROVIDER_HEADER_TENANT", "tenant")
	original := ProviderConfig{Headers: map[string]string{"x-tenant": "${PROVIDER_HEADER_TENANT}"}}
	resolved := original
	if err := resolved.ResolveForInference(); err != nil {
		t.Fatal(err)
	}
	if resolved.Headers["X-Tenant"] != "tenant" || original.Headers["x-tenant"] != "${PROVIDER_HEADER_TENANT}" {
		t.Fatal("resolution did not preserve the unmodified source snapshot")
	}
}
