package music

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestConfiguredGeminiCredentialScope(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "ambient-key")
	t.Setenv("TEST_MUSIC_CUSTOM_GEMINI_KEY", "custom-key")
	t.Setenv("TEST_MUSIC_UNSET_GEMINI_KEY", "")
	const customRoot = "https://gateway.invalid/gemini"
	for _, tc := range []struct {
		name string
		pc   config.ProviderConfig
		key  string
		err  string
	}{
		{name: "default root can use ambient key", key: "ambient-key"},
		{name: "custom root rejects ambient key", pc: config.ProviderConfig{BaseURL: customRoot, ResolvedAPIKey: "ambient-key"}, err: "requires an explicit providers.gemini.api_key"},
		{name: "empty explicit key does not fall back", pc: config.ProviderConfig{BaseURL: customRoot, APIKey: "$TEST_MUSIC_UNSET_GEMINI_KEY"}, err: "requires an explicit providers.gemini.api_key"},
		{name: "explicit environment reference is allowed", pc: config.ProviderConfig{BaseURL: customRoot, APIKey: "$TEST_MUSIC_CUSTOM_GEMINI_KEY"}, key: "custom-key"},
		{name: "proxy token stays bound to its root", pc: config.ProviderConfig{BaseURL: customRoot, ProxyBinding: customRoot, ResolvedAPIKey: "proxy-token"}, key: "proxy-token"},
		{name: "proxy token not sent to a different root", pc: config.ProviderConfig{BaseURL: customRoot, ProxyBinding: "https://proxy.invalid/gemini", ResolvedAPIKey: "proxy-token"}, err: "invalid credential proxy binding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{"gemini": tc.pc}}
			p, err := NewConfiguredGeminiProvider(cfg, "gemini")
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.apiKey != tc.key {
				t.Fatal("provider used a different credential source")
			}
		})
	}
}

func TestConfiguredProvidersRequests(t *testing.T) {
	for _, name := range []string{"venice", "elevenlabs"} {
		t.Run(name, func(t *testing.T) {
			var path string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				if r.Header.Get("X-Gateway") != "local" {
					t.Error("missing music gateway header")
				}
				if name == "elevenlabs" && (r.Header.Get("Xi-Api-Key") != "key" || r.Header.Get("Accept") != "audio/*") {
					t.Error("invalid ElevenLabs auth or encoding")
				}
				http.Error(w, "test", 400)
			}))
			defer s.Close()
			cfg := &config.Config{}
			if name == "venice" {
				cfg.Music.Venice.BaseURL = s.URL + "/proxy/"
				cfg.Music.Venice.Headers = map[string]string{"X-Gateway": "local"}
				p, err := NewConfiguredVeniceProvider(cfg, "key")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = p.Generate(context.Background(), Request{Prompt: "hi"})
			} else {
				cfg.Music.ElevenLabs.BaseURL = s.URL + "/proxy/"
				cfg.Music.ElevenLabs.Headers = map[string]string{"X-Gateway": "local", "Xi-Api-Key": "spoof", "Accept": "spoof"}
				p, err := NewConfiguredElevenLabsProvider(cfg, "key")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = p.Generate(context.Background(), Request{Prompt: "hi"})
			}
			want := "/proxy/audio/queue"
			if name == "elevenlabs" {
				want = "/proxy/v1/music"
			}
			if path != want {
				t.Fatalf("path %q want %q", path, want)
			}
		})
	}
}

func TestConfiguredGeminiAliasHeaders(t *testing.T) {
	t.Setenv("TEST_LYRIA_GATEWAY", "alias")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gateway/interactions" || r.Header.Get("X-Gateway") != "alias" || r.Header.Get("X-Goog-Api-Key") != "alias-key" {
			t.Error("Gemini music did not use the selected account's endpoint, headers and key")
		}
		fmt.Fprint(w, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"audio","mime_type":"audio/mpeg","data":"bXVzaWM="}]}]}`)
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"gemini":       {Headers: map[string]string{"X-Gateway": "other"}},
		"gemini-music": {Type: config.ProviderTypeGemini, APIKey: "alias-key", BaseURL: server.URL + "/gateway", Headers: map[string]string{"X-Gateway": "${TEST_LYRIA_GATEWAY}", "X-Goog-Api-Key": "spoof"}},
	}}
	p, err := NewConfiguredGeminiProvider(cfg, "gemini-music")
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Generate(context.Background(), Request{Prompt: "bell"})
	if err != nil || string(result.Data) != "music" {
		t.Fatalf("result = %v, error = %v", result, err)
	}
}

func TestVeniceMusicSkipsHeadersOnSignedOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxy/signed" {
			if r.Header.Get("X-Gateway") != "" || r.Header.Get("Authorization") != "" {
				t.Error("signed output received gateway credentials")
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			fmt.Fprint(w, "audio")
			return
		}
		if r.Header.Get("X-Gateway") != "local" || r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing auth or gateway header on queue/retrieve")
		}
		switch r.URL.Path {
		case "/proxy/audio/queue":
			fmt.Fprint(w, `{"queue_id":"job"}`)
		case "/proxy/audio/retrieve":
			fmt.Fprintf(w, `{"status":"COMPLETED","url":"http://%s/proxy/signed?sig=fixture"}`, r.Host)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	cfg := &config.Config{}
	cfg.Music.Venice.BaseURL = server.URL + "/proxy"
	cfg.Music.Venice.Headers = map[string]string{"X-Gateway": "local"}
	p, err := NewConfiguredVeniceProvider(cfg, "key")
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Generate(context.Background(), Request{Prompt: "bell"})
	if err != nil || string(result.Data) != "audio" {
		t.Fatalf("result = %v, error = %v", result, err)
	}
}
