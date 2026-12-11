package config

import "testing"

func TestProxyDiscoverySkipsRelayFamily(t *testing.T) {
	payload := proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{
		{ID: "service", Family: "relay", Routes: []proxyDiscoveredRoute{{Name: "ignored", LocalPrefix: "invalid"}}},
		{ID: "inference", Family: "inference", Routes: []proxyDiscoveredRoute{{Name: "inference", LocalPrefix: "/inference/"}}},
	}, Defaults: map[string]proxyDiscoveredDefault{"future": {Provider: "service", Route: "ignored"}}}
	cat, err := validateDiscoveryPayload(payload)
	if err != nil || len(cat.Providers) != 1 || cat.Providers["inference"].ID == "" || len(cat.Defaults) != 0 {
		t.Fatalf("relay interfered with discovery: %+v, %v", cat, err)
	}
}
