package proxy

import (
	"net/http"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
)

// probeRoute picks the provider's first enabled testable destination.
// Companion profiles have no probe, so this is the primary inference route.
func probeRoute(provider string, routes []activeRoute) (activeRoute, providercheck.Probe, bool) {
	for _, r := range routes {
		probe, testable := providercheck.ForProfile(r.Profile)
		if r.Provider != provider || !r.Enabled || !testable {
			continue
		}
		dest := r
		for _, rule := range r.rules {
			if rule.pathPrefix == "/" {
				dest = rule
			}
		}
		if dest.target != nil {
			dest.Name = r.Name
			return dest, probe, true
		}
	}
	return activeRoute{}, providercheck.Probe{}, false
}

// providerCheckAPI sends the probe with the route's real upstream credentials,
// through the same account custody as client traffic.
func (s *Service) providerCheckAPI(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	_, exists := s.snap.config.Providers[name]
	ar, probe, ok := probeRoute(name, s.snap.routes)
	s.mu.RUnlock()
	switch {
	case !exists:
		fail(w, 404, "Provider not found")
	case !ok:
		jsonReply(w, 200, providercheck.Untestable())
	case !s.routePolicyAllows(ar, http.MethodGet, "/"+probe.Path):
		jsonReply(w, 200, providercheck.PolicyDenied(ar.Name))
	default:
		var transport http.RoundTripper = s.transport
		if ar.Account != "" {
			transport = &accountTransport{service: s, base: s.transport, route: ar}
		}
		target := providercheck.Target{Route: ar.Name, URL: ar.target, Header: ar.headers, Transport: transport}
		jsonReply(w, 200, providercheck.Run(r.Context(), target, probe, providercheck.AccountErrors{Unavailable: errAccountUnavailable, Limited: errAccountRefreshLimited}))
	}
}
