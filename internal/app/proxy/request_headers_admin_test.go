package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func assertRequestHeaderRules(t *testing.T, s *Service, cookie *http.Cookie, csrf string, want []string) {
	t.Helper()
	state := proxyResponse[struct {
		StripRequestHeaders []string `json:"strip_request_headers"`
	}](t, adminRequest(s, "GET", "state", nil, cookie, csrf), http.StatusOK)
	if state.StripRequestHeaders == nil || !slices.Equal(state.StripRequestHeaders, want) {
		t.Fatalf("state rules = %#v, want array %v", state.StripRequestHeaders, want)
	}
}

func TestStripRequestHeadersAdminLifecycle(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	assertRequestHeaderRules(t, s, cookie, csrf, nil)

	lookups := 0
	stubUpstreamSRV(t, func(string) (string, error) {
		lookups++
		return "https://api.example.test/v1", nil
	})
	if w := adminRequest(s, "PUT", "secrets", map[string]string{"name": "key", "value": "fixture-secret"}, cookie, csrf); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	r := route("svc", "/svc/", "srv://_inference._tcp.example.test/v1", "X-Local", "key")
	configure(t, s, Config{Routes: []Route{r}}, s.snap.secrets)
	token := caller(t, s, r.Name)
	money := MoneySettings{Timezone: "Australia/Sydney"}
	if w := adminRequest(s, "PUT", "money", money, cookie, csrf); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	old, discoveries := s.snap, lookups
	want := []string{"X-Edge-Trace", "x-internal-*"}
	payload := map[string]any{"revision": old.revision, "strip_request_headers": want}
	if w := adminRequest(s, "PUT", "strip-request-headers", payload, nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatal(w.Code, w.Body)
	}
	if w := adminRequest(s, "PUT", "strip-request-headers", payload, cookie, ""); w.Code != http.StatusForbidden {
		t.Fatal(w.Code, w.Body)
	}
	saved := proxyResponse[map[string]int64](t, adminRequest(s, "PUT", "strip-request-headers", payload, cookie, csrf), http.StatusOK)
	if saved["revision"] != old.revision+1 || s.snap.revision != saved["revision"] || lookups != discoveries {
		t.Fatalf("save returned %v; old revision=%d, discovery calls=%d (was %d)", saved, old.revision, lookups, discoveries)
	}
	if s.snap.routes[0].target.String() != old.routes[0].target.String() || s.snap.routes[0].headers.Get("X-Upstream-Key") != "Real fixture-secret" || len(old.config.StripRequestHeaders) != 0 {
		t.Fatal("save changed the pinned upstream, upstream credential or previous snapshot")
	}
	if _, err := s.store.authorize(token, s.snap.routes[0]); err != nil {
		t.Fatalf("save invalidated caller grant: %v", err)
	}
	assertMoneySettingsViews(t, s, money)
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_proxy/client/v2/providers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "strip_request_headers") || strings.Contains(w.Body.String(), want[0]) {
		t.Fatalf("client discovery: %d %s", w.Code, w.Body)
	}

	active := s.snap
	for _, tc := range []struct {
		name string
		body map[string]any
		want int
	}{
		{"stale", payload, http.StatusConflict},
		{"omitted", map[string]any{"revision": active.revision}, http.StatusBadRequest},
		{"null", map[string]any{"revision": active.revision, "strip_request_headers": nil}, http.StatusBadRequest},
		{"not an array", map[string]any{"revision": active.revision, "strip_request_headers": "X-Other"}, http.StatusBadRequest},
		{"null entry", map[string]any{"revision": active.revision, "strip_request_headers": []any{nil}}, http.StatusBadRequest},
		{"invalid rule", map[string]any{"revision": active.revision, "strip_request_headers": []string{"X-Other", "X-Secret: pasted-value"}}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := adminRequest(s, "PUT", "strip-request-headers", tc.body, cookie, csrf)
			if w.Code != tc.want || s.snap != active || strings.Contains(w.Body.String(), "pasted-value") {
				t.Fatalf("rejected save: %d %s", w.Code, w.Body)
			}
		})
	}
	if lookups != discoveries {
		t.Fatal("rejected write rediscovered upstream")
	}

	execProxySQL(t, s.store, `CREATE TRIGGER reject_header_rules BEFORE UPDATE ON configuration BEGIN SELECT RAISE(ABORT, 'fixture'); END`)
	payload = map[string]any{"revision": active.revision, "strip_request_headers": []string{}}
	if w := adminRequest(s, "PUT", "strip-request-headers", payload, cookie, csrf); w.Code != http.StatusServiceUnavailable || s.snap != active {
		t.Fatalf("failed commit: %d %s", w.Code, w.Body)
	}
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	execProxySQL(t, s.store, "DROP TRIGGER reject_header_rules")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	cookie, csrf = loginAdmin(t, restarted)
	assertRequestHeaderRules(t, restarted, cookie, csrf, want)
	payload["revision"] = restarted.snap.revision
	proxyResponse[map[string]int64](t, adminRequest(restarted, "PUT", "strip-request-headers", payload, cookie, csrf), http.StatusOK)
	assertRequestHeaderRules(t, restarted, cookie, csrf, nil)
}

func TestStripRequestHeadersOtherAdminWriters(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	exported := adminRequest(s, "GET", "export", nil, cookie, csrf)
	if exported.Code != http.StatusOK || !strings.Contains(exported.Body.String(), "strip_request_headers: []") {
		t.Fatalf("empty export: %d %s", exported.Code, exported.Body)
	}
	importYAML := func(body string, status int) {
		t.Helper()
		w := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "yaml": body}, cookie, csrf)
		if w.Code != status {
			t.Fatalf("import: %d %s", w.Code, w.Body)
		}
	}
	importYAML("routes: []\nstrip_request_headers: [X-Edge, 'X-Internal-*']\n", http.StatusOK)
	want := []string{"X-Edge", "X-Internal-*"}
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	if w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{}}, cookie, csrf); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	proxyResponse[map[string]int64](t, adminRequest(s, "PUT", "defaults", map[string]any{"revision": s.snap.revision, "defaults": map[string]string{}}, cookie, csrf), http.StatusOK)
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	importYAML("routes: []\n", http.StatusOK)
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	importYAML("routes: []\nstrip_request_headers:\n", http.StatusBadRequest)
	assertRequestHeaderRules(t, s, cookie, csrf, want)
	importYAML("routes: []\nstrip_request_headers: [X-Other]\n", http.StatusOK)
	assertRequestHeaderRules(t, s, cookie, csrf, []string{"X-Other"})
	importYAML(exported.Body.String(), http.StatusOK)
	assertRequestHeaderRules(t, s, cookie, csrf, nil)
}
