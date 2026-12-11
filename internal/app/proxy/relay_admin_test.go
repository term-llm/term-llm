package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
)

func TestRelayAdminApprovalAndScopeChange(t *testing.T) {
	s := testService(t)
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(r.Header.Get("Api-Username"))) })
	configure(t, s, relayConfig(up.URL, "Api-Username"), relaySecrets)
	execProxySQL(t, s.store, "INSERT INTO secrets(name,value) VALUES(?,?)", "relay-key", relaySecrets["relay-key"].Value)
	cookie, csrf := loginAdmin(t, s)
	c := relayClient(t, s, "Alice", "original")
	patch := func(rev int64, values any) *httptest.ResponseRecorder {
		return adminRequest(s, "PUT", "callers", map[string]any{"id": c.Caller.ID, "revision": rev, "provider_changes": []map[string]any{
			{"id": "relay-api", "approved": true, "client_values": values},
		}}, cookie, csrf)
	}
	for _, invalid := range []any{nil, map[string]string{"unknown": "a"}, map[string]string{"api-username": "a", "Api-Username": "b"},
		map[string]any{"Api-Username": nil}, map[string]string{"Api-Username": "bad\nvalue"}, map[string]string{"Api-Username": "${USER}"},
		map[string]string{"Api-Username": "$(whoami)"}, map[string]string{"Api-Username": strings.Repeat("a", 1025)}} {
		if w := patch(s.snap.revision, invalid); w.Code != 400 {
			t.Fatalf("invalid slot value accepted: %d %s", w.Code, w.Body)
		}
	}
	check := func(status int, want string) {
		t.Helper()
		w := relayRequest(s, c.Token, "GET", "/posts.json", nil, nil)
		if w.Code != status || status == 200 && w.Body.String() != want {
			t.Fatalf("relay: %d %q; want %d %q", w.Code, w.Body, status, want)
		}
	}
	check(200, "original")
	proxyResponse[map[string]bool](t, patch(s.snap.revision, map[string]string{"API-USERNAME": "updated"}), 200)
	check(200, "updated")
	state := func() Caller {
		out := proxyResponse[struct{ Callers []Caller }](t, adminRequest(s, "GET", "state", nil, cookie, csrf), 200)
		for _, caller := range out.Callers {
			if caller.ID == c.Caller.ID {
				return caller
			}
		}
		t.Fatal("client missing in admin state")
		return Caller{}
	}
	if a := state(); a.ClientValues["relay-route"]["Api-Username"] != "updated" || !slices.Equal(a.Grants, []string{"relay-route"}) {
		t.Fatalf("wrong Access projection: %+v", a)
	}
	execProxySQL(t, s.store, "UPDATE grants SET client_values='{}' WHERE caller=?", c.Caller.ID)
	check(401, "")
	if a := state(); len(a.Grants) != 0 || len(a.ClientValues) != 0 {
		t.Fatalf("incomplete grant advertised: %+v", a)
	}
	proxyResponse[map[string]bool](t, patch(s.snap.revision, map[string]string{"Api-Username": "restored"}), 200)
	before := s.snap.routes[0].authority
	cfg := s.snap.config
	cfg.Routes = slices.Clone(cfg.Routes)
	cfg.Routes[0].RateLimitPerMinute = new(99)
	save := func() {
		proxyResponse[map[string]int64](t, adminRequest(s, "PUT", "config", map[string]any{
			"revision": s.snap.revision, "routes": cfg.Routes, "providers": cfg.Providers,
		}, cookie, csrf), 200)
	}
	save()
	if s.snap.routes[0].authority != before {
		t.Fatal("rate limit entered the grant scope")
	}
	check(200, "restored")
	oldRevision := s.snap.revision
	cfg.Routes[0].ClientValues = []string{"Api-Username", "X-Region"}
	save()
	if before == s.snap.routes[0].authority {
		t.Fatal("slot addition did not change authority")
	}
	check(401, "")
	proxyResponse[map[string]string](t, patch(oldRevision, map[string]string{"Api-Username": "updated"}), 409)
	proxyResponse[map[string]bool](t, patch(s.snap.revision, map[string]string{"Api-Username": "updated", "X-Region": "eu"}), 200)
	check(200, "updated")
	cfg.Routes[0].ClientValues = []string{"Api-Username"}
	save()
	check(401, "")
}

func TestRelayManageApprovalAndBrowserPreview(t *testing.T) {
	s := testService(t)
	var dispatched atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		_, _ = w.Write([]byte(r.Header.Get("Api-Username")))
	})
	cookie, csrf := loginAdmin(t, s)
	cfg := relayConfig(up.URL+"/base", "api-username")
	cfg.Routes[0].RateLimitPerMinute = new(10)
	cfg.Routes[0].SetHeaders["X-Fixed"] = HeaderRule{Value: new("constant")}
	proxyResponse[map[string]string](t, adminRequest(s, "POST", "providers", map[string]any{
		"revision": s.snap.revision, "family": "relay", "name": "relay-api", "label": "Test relay", "route": cfg.Routes[0], "value": "write-only-secret",
	}, cookie, csrf), 400) // New secrets must be referenced under the provider name.
	cfg.Routes[0].SetHeaders["Api-Key"] = HeaderRule{Secret: "relay-api", Prefix: "Token "}
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "providers", map[string]any{
		"revision": s.snap.revision, "family": "relay", "name": "relay-api", "label": "Test relay", "route": cfg.Routes[0], "value": "write-only-secret",
	}, cookie, csrf), 201)
	state := proxyResponse[struct {
		Providers []adminProviderInfo `json:"providers"`
		Routes    []adminRouteInfo    `json:"routes"`
	}](t, adminRequest(s, "GET", "state", nil, cookie, csrf), 200)
	if len(state.Providers) != 1 || state.Providers[0].Family != "relay" || len(state.Routes) != 1 || !slices.Equal(state.Routes[0].ClientValues, []string{"Api-Username"}) || *state.Routes[0].RateLimitPerMinute != 10 {
		t.Fatalf("wrong admin relay state: %+v", state)
	}
	key := issueAdminKey(t, s, cookie, csrf, "Manage")
	manage := func(method, path, who string) *httptest.ResponseRecorder {
		in := map[string]any{"revision": s.snap.revision, "grants": []string{"relay-route"}}
		if method == "POST" {
			in["name"] = "Machine"
		}
		if who != "" {
			in["client_values"] = map[string]any{"relay-route": map[string]string{"api-username": who}}
		}
		return manageRequest(s, method, path, key.Token, in)
	}
	proxyResponse[map[string]string](t, manage("POST", "clients", ""), 400)
	created := proxyResponse[issuedMachineClient](t, manage("POST", "clients", "first"), 201)
	paths := proxyResponse[struct{ Routes []manageRouteInfo }](t, manageRequest(s, "GET", "routes", key.Token, nil), 200)
	if len(paths.Routes) != 1 || paths.Routes[0].Family != "relay" || !slices.Equal(paths.Routes[0].ClientValues, []string{"Api-Username"}) || *paths.Routes[0].RateLimitPerMinute != 10 {
		t.Fatalf("wrong manage route projection: %+v", paths)
	}
	grantPath := "clients/" + created.Client.ID + "/grants"
	proxyResponse[map[string]string](t, manage("PUT", grantPath, ""), 400)
	proxyResponse[map[string]Caller](t, manage("PUT", grantPath, "second"), 200)
	previewPath := "providers/relay-api/preview"
	preview := func(path, client string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := adminRequest(s, "POST", previewPath, map[string]string{"path": path, "client_id": client, "method": "GET"}, cookie, csrf)
		if w.Code != status {
			t.Fatalf("preview %s: got %d %s, want %d", path, w.Code, w.Body, status)
		}
		return w
	}
	w := preview("/t/a%2Fb?sort=date", created.Client.ID, 200)
	if strings.Contains(w.Body.String(), "write-only-secret") || strings.Contains(w.Body.String(), "Token ") {
		t.Fatalf("preview included secret: %s", w.Body)
	}
	out := proxyResponse[forwardhttp.Preview](t, w, 200)
	if !out.Allowed || out.MatchedEntry != "GET /t/*" || out.UpstreamURL != up.URL+"/base/t/a%2Fb?sort=date" || out.ManagedHeaders["Api-Key"] != "[redacted]" || out.ManagedHeaders["Api-Username"] != "second" || out.ManagedHeaders["X-Fixed"] != "constant" {
		t.Fatalf("wrong preview: %+v", out)
	}
	for _, test := range []struct{ path, reason string }{{"/no", "policy_denied"}, {"/posts.json?api_key=secret", "query_rejected"}} {
		out := proxyResponse[forwardhttp.Preview](t, preview(test.path, created.Client.ID, 200), 200)
		if out.Allowed || out.Reason != test.reason {
			t.Fatalf("wrong refusal: %+v", out)
		}
	}
	preview("https://other.example.test/", created.Client.ID, 400)
	preview("/posts.json", "no-such-client", 404)
	unauth := adminRequest(s, "POST", previewPath, map[string]string{"path": "/", "method": "GET", "client_id": created.Client.ID}, nil, "")
	if unauth.Code != 401 {
		t.Fatalf("preview accepted unauthenticated caller: %d", unauth.Code)
	}
	if d := manageRequest(s, "POST", previewPath, key.Token, nil); d.Code != 404 {
		t.Fatalf("preview exposed to management API: %d", d.Code)
	}
	req := httptest.NewRequest("GET", "/_proxy/client/v2/providers", nil)
	req.Header.Set("Authorization", "Bearer "+created.Token)
	discovery := httptest.NewRecorder()
	s.ServeHTTP(discovery, req)
	if d := proxyResponse[struct{ Providers []clientProviderInfo }](t, discovery, 200); len(d.Providers) != 0 {
		t.Fatalf("relay leaked into discovery: %+v", d)
	}
	if dispatched.Load() != 0 {
		t.Fatal("preview or discovery contacted upstream")
	}
	if w := relayRequest(s, created.Token, "GET", "/posts.json", nil, nil); w.Code != 200 || w.Body.String() != "second" {
		t.Fatalf("manage reapproval did not replace the value: %d %s", w.Code, w.Body)
	}
}
