package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
)

func relayConfig(url string, slots ...string) Config {
	return Config{Providers: map[string]Provider{"relay-api": {Family: "relay"}}, Routes: []Route{{
		Name: "relay-route", Provider: "relay-api", LocalPrefix: "/relay/", Upstream: url, Enabled: true,
		CallerAuth: Auth{Header: "X-Relay-Token", Prefix: "Local "}, SetHeaders: map[string]HeaderRule{"Api-Key": {Secret: "relay-key"}},
		Allow: []string{"GET /t/*", "GET =/posts.json", "POST =/posts.json"}, ClientValues: slots,
	}}}
}

var relaySecrets = map[string]material{"relay-key": {Value: "synthetic-upstream-secret"}}

func TestRelayValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Config, *Route)
	}{
		{"srv", func(_ *Config, r *Route) { r.Upstream = "srv://example.test" }},
		{"http", func(_ *Config, r *Route) { r.Upstream = "http://example.test" }},
		{"unsafe flag", func(_ *Config, r *Route) { r.AllowHTTP = true }},
		{"query in upstream", func(_ *Config, r *Route) { r.Upstream += "?" }},
		{"empty allow", func(_ *Config, r *Route) { r.Allow = nil }},
		{"trace", func(_ *Config, r *Route) { r.Allow = []string{"TRACE /*"} }},
		{"connect", func(_ *Config, r *Route) { r.Allow = []string{"CONNECT /*"} }},
		{"rules", func(_ *Config, r *Route) { r.Rules = []RouteRule{{PathPrefix: "/x/"}} }},
		{"account", func(_ *Config, r *Route) { r.Account = "trusted" }},
		{"websocket", func(_ *Config, r *Route) { r.WebSocket = true }},
		{"profile", func(_ *Config, r *Route) { r.Profile = "openai" }},
		{"usage", func(_ *Config, r *Route) { r.Usage = "auto" }},
		{"billing", func(_ *Config, r *Route) { r.Billing = "plan" }},
		{"client", func(c *Config, _ *Route) {
			c.Providers["relay-api"] = Provider{Family: "relay", Client: &proxyprofile.ClientProviderConfig{}}
		}},
		{"redirects passthrough", func(_ *Config, r *Route) { r.Redirects = "passthrough" }},
		{"two routes", func(c *Config, r *Route) {
			other := *r
			other.Name, other.LocalPrefix = "other", "/other/"
			c.Routes = append(c.Routes, other)
		}},
		{"zero limit", func(_ *Config, r *Route) { r.RateLimitPerMinute = new(0) }},
		{"negative limit", func(_ *Config, r *Route) { r.RateLimitPerMinute = new(-1) }},
		{"excessive limit", func(_ *Config, r *Route) { r.RateLimitPerMinute = new(100001) }},
		{"slots outside relay", func(c *Config, r *Route) { c.Providers[r.Provider] = Provider{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := relayConfig("https://api.example.test/base", "Api-Username")
			tc.edit(&c, &c.Routes[0])
			if _, err := compile(c, 1, relaySecrets); err == nil {
				t.Fatal("invalid relay accepted")
			}
		})
	}
	for _, slots := range [][]string{{"bad header"}, {"Cookie"}, {"Connection"}, {"Authorization"}, {"X-Api-Key"}, {"api-key"}, {"x-goog-api-key"}, {"x-relay-token"}, {"X-Extra", "x-extra"}, {"A", "B", "C", "D", "E", "F", "G", "H", "I"}} {
		c := relayConfig("https://api.example.test", slots...)
		if _, err := compile(c, 1, relaySecrets); err == nil {
			t.Errorf("accepted slots %v", slots)
		}
	}
	c := relayConfig("https://api.mistral.ai/v1", "X-User")
	c.Routes[0].SetHeaders["x-user"] = HeaderRule{Value: new("fixed")}
	if _, err := compile(c, 1, relaySecrets); err == nil {
		t.Fatal("slot collides with fixed header")
	}
	delete(c.Routes[0].SetHeaders, "x-user")
	c.Routes[0].Allow = []string{"GET /*"}
	snap, err := compile(c, 1, relaySecrets)
	if err != nil || snap.routes[0].Redirects != "refuse" || snap.routes[0].Usage != "off" {
		t.Fatalf("relay defaults: %v, %v", snap, err)
	}
}

func TestRelayConfigValidationOnEveryIngress(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	c := relayConfig("https://api.example.test")
	c.Routes[0].SetHeaders = nil
	c.Routes[0].Allow = nil
	out := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": c.Routes, "providers": c.Providers}, cookie, csrf)
	if out.Code != 400 || !strings.Contains(out.Body.String(), "allow entry") {
		t.Fatalf("admin JSON: %d %s", out.Code, out.Body)
	}
	const fixture = `providers:
  relay-api: {family: relay}
routes:
  - name: relay-route
    provider: relay-api
    local_prefix: /relay/
    upstream: https://api.example.test
`
	out = adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "yaml": fixture}, cookie, csrf)
	if out.Code != 400 || !strings.Contains(out.Body.String(), "allow entry") {
		t.Fatalf("YAML import: %d %s", out.Code, out.Body)
	}
	opts := s.opts
	opts.StateDir = filepath.Join(t.TempDir(), "state")
	opts.ConfigFile = filepath.Join(t.TempDir(), "operator.yaml")
	if err := os.WriteFile(opts.ConfigFile, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if next, err := Open(opts); err == nil {
		next.Close()
		t.Fatal("operator file accepted invalid relay")
	} else if !strings.Contains(err.Error(), "allow entry") {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.ConfigFile, []byte(fixture+"    allow: [GET /*]\n    client_values: [Api-Username]\n    rate_limit_per_minute: 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if r := next.snap.routes[0]; !r.relay || len(r.ClientValues) != 1 || *r.RateLimitPerMinute != 2 {
		t.Fatalf("operator relay not compiled: %+v", r)
	}
}
