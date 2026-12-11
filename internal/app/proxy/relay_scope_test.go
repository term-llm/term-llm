package proxy

import (
	"net/url"
	"testing"
)

func TestLegacyGrantFingerprint(t *testing.T) {
	const want = "893cfb1254147237d97adecfbb7c62b0f684826e6d840c71222e2e084a564d9e"
	u, err := url.Parse("https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	r := Route{Upstream: u.String(), SetHeaders: map[string]HeaderRule{"X-Api-Key": {Secret: "key", Prefix: "Bearer "}}, Allow: []string{"GET =/models"}}
	if got := routeAuthority(r, "https://example.test:443", u); got != want {
		t.Fatalf("legacy authority = %s, want %s", got, want)
	}
}

func TestRelayGrantFingerprintIncludesCallerAuthRedirectsAndSlots(t *testing.T) {
	cfg := relayConfig("https://example.test", "X-Slot")
	base, err := compile(cfg, 1, relaySecrets)
	if err != nil {
		t.Fatal(err)
	}
	ar := base.routes[0]
	for _, tc := range []struct {
		name string
		edit func(*Route)
	}{
		{"header", func(r *Route) { r.CallerAuth.Header = "X-New-Token" }},
		{"prefix", func(r *Route) { r.CallerAuth.Prefix = "Different " }},
		{"redirects", func(r *Route) { r.Redirects = "passthrough" }},
		{"slots", func(r *Route) { r.ClientValues = []string{"Y-Slot"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ar.Route
			tc.edit(&r)
			if routeAuthority(r, ar.origin, ar.target) == ar.authority {
				t.Fatalf("%s not in scope", tc.name)
			}
		})
	}
	cfg.Routes[0].ClientValues = []string{"x-SLOT"}
	cfg.Routes[0].CallerAuth.Header = "x-relay-token"
	cfg.Routes[0].Redirects = "refuse"
	next, err := compile(cfg, 2, relaySecrets)
	if err != nil || next.routes[0].authority != ar.authority {
		t.Fatalf("equivalent relay changed scope: %v", err)
	}
}
