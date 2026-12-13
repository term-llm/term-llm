package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func relayClient(t *testing.T, s *Service, name, value string) issuedBrowserCaller {
	t.Helper()
	cookie, csrf := loginAdmin(t, s)
	return proxyResponse[issuedBrowserCaller](t, adminRequest(s, "POST", "callers", map[string]any{
		"name": name, "revision": s.snap.revision, "providers": []string{"relay-api"},
		"client_values": map[string]any{"relay-route": map[string]string{"api-username": value}},
	}, cookie, csrf), 201)
}

func relayUpstream(t *testing.T, s *Service, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	up := httptest.NewTLSServer(handler)
	t.Cleanup(up.Close)
	s.transport.TLSClientConfig = up.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return up
}

func relayRequest(s *Service, token, method, path string, body io.Reader, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/relay"+path, body)
	req.Header.Set("X-Relay-Token", "Local "+token)
	if edit != nil {
		edit(req)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestRelayManagedHeadersAndConcurrentGrantIsolation(t *testing.T) {
	s := testService(t)
	var dispatched atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		if got := r.Header.Values("Api-Key"); len(got) != 1 || got[0] != relaySecrets["relay-key"].Value {
			t.Errorf("fixed key not substituted: %v", got)
		}
		if r.Header.Get("X-Relay-Token") != "" || r.Trailer.Get("Api-Key") != "" || r.Trailer.Get("Api-Username") != "" {
			t.Errorf("caller headers leaked: %v %v", r.Header, r.Trailer)
		}
		io.WriteString(w, r.Header.Get("Api-Username"))
	})
	configure(t, s, relayConfig(up.URL, "Api-Username"), relaySecrets)
	a, b := relayClient(t, s, "Alice", "alice"), relayClient(t, s, "Bob", "bob")
	var wg sync.WaitGroup
	for _, pair := range []struct{ token, want string }{{a.Token, "alice"}, {b.Token, "bob"}} {
		for range 8 {
			wg.Go(func() {
				w := relayRequest(s, pair.token, "POST", "/posts.json", strings.NewReader("payload"), func(r *http.Request) {
					r.Header["aPi-uSeRnAmE"] = []string{"spoofed"}
					r.ContentLength = -1
					r.Trailer = http.Header{"aPi-kEy": {"spoofed trailer"}}
				})
				if w.Code != 200 || w.Body.String() != pair.want {
					t.Errorf("got %d %q, want %s", w.Code, w.Body.String(), pair.want)
				}
			})
		}
	}
	wg.Wait()
	if s.snap.routes[0].headers.Get("Api-Username") != "" {
		t.Fatal("snapshot headers changed")
	}
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.Header["Api-Username"] = []string{"a", "b"} },
		func(r *http.Request) { r.Header.Set("Api-Key", "a"); r.Header["api-key"] = []string{"b"} },
		func(r *http.Request) {
			r.Header.Set("Api-Username", "a")
			r.Trailer = http.Header{"api-username": {"b"}}
		},
		func(r *http.Request) { r.Trailer = http.Header{"Api-Key": {"a", "b"}} },
		func(r *http.Request) {
			r.Header.Set("Api-Username", "a")
			r.ContentLength = -1
			r.Trailer = http.Header{"Api-Username": nil}
			r.Body = &relayEOFBody{Reader: strings.NewReader("body"), finish: func() { r.Trailer.Add("Api-Username", "late") }}
		},
	} {
		w := relayRequest(s, a.Token, "POST", "/posts.json", strings.NewReader("body"), edit)
		if w.Code != 400 {
			t.Errorf("duplicate: %d %s", w.Code, w.Body)
		}
	}
	if dispatched.Load() != 16 {
		t.Fatalf("duplicate was dispatched: %d total", dispatched.Load())
	}
}

type relayEOFBody struct {
	io.Reader
	finish func()
}

func (b *relayEOFBody) Close() error { return nil }
func (b *relayEOFBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.finish()
	}
	return n, err
}

// A relay spools chunked bodies after admission but before rewriting the
// request. Change the policy at EOF to exercise that gap without timing races.
func TestRelayHeaderRulesUseAdmittedSnapshot(t *testing.T) {
	s := testService(t)
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Header.Get("X-Edge-Id"))
	})
	configure(t, s, relayConfig(up.URL, "Api-Username"), relaySecrets)
	client := relayClient(t, s, "Reader", "reader")
	cookie, csrf := loginAdmin(t, s)
	for i, want := range []string{"incoming", ""} {
		w := relayRequest(s, client.Token, "POST", "/posts.json", strings.NewReader("payload"), func(r *http.Request) {
			r.Header.Set("X-Edge-Id", "incoming")
			if i == 0 {
				r.ContentLength = -1
				r.Body = &relayEOFBody{Reader: r.Body, finish: func() {
					update := adminRequest(s, "PUT", "strip-request-headers", map[string]any{
						"revision": s.snap.revision, "strip_request_headers": []string{"X-Edge-*"},
					}, cookie, csrf)
					if update.Code != http.StatusOK {
						t.Errorf("saving header rules: %d %s", update.Code, update.Body)
					}
				}}
			}
		})
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("request %d: got %d %q, want 200 %q", i, w.Code, w.Body, want)
		}
	}
}

func TestRelayHistoryQueryAndRateLimit(t *testing.T) {
	s := testService(t)
	var dispatched atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, _ *http.Request) { dispatched.Add(1); w.WriteHeader(204) })
	c := relayConfig(up.URL, "Api-Username")
	c.Routes[0].RateLimitPerMinute = new(2)
	configure(t, s, c, relaySecrets)
	a, b := relayClient(t, s, "Alice", "alice"), relayClient(t, s, "Bob", "bob")
	check := func(token, path string, status int, label, rule, outcome, username string) {
		t.Helper()
		w := relayRequest(s, token, "GET", path, nil, nil)
		if w.Code != status {
			t.Fatalf("%s: got %d %s; want %d", path, w.Code, w.Body, status)
		}
		if status == 429 {
			retry, err := strconv.Atoi(w.Header().Get("Retry-After"))
			if err != nil || retry < 1 || retry > 60 {
				t.Fatalf("wrong Retry-After: %v (%v)", retry, err)
			}
		}
		records, _, err := s.store.records(url.Values{"id": {w.Header().Get("X-Term-LLM-Proxy-Request-ID")}}, 1)
		if err != nil || len(records) != 1 {
			t.Fatalf("%s: wrong records: %+v (%v)", path, records, err)
		}
		r := records[0]
		if !r.Relay || r.Upstream != up.URL || r.Path != label || r.Rule != rule || r.Outcome != outcome {
			t.Fatalf("%s: wrong record: %+v; want path %q, rule %q, outcome %q, origin %q", path, r, label, rule, outcome, up.URL)
		}
		if username == "" && r.ClientValues != nil || username != "" && (len(r.ClientValues) != 1 || r.ClientValues["Api-Username"] != username) {
			t.Fatalf("%s: applied client values %+v; want username %q", path, r.ClientValues, username)
		}
	}
	for _, q := range []string{"api_key", "ACCESS-TOKEN", "api-username", "x_RELAY_TOKEN", "%41pi_Key", "unparseable%ZZ", "a=1;api_key"} {
		check(a.Token, "/t/private?"+q+"=value", 400, "/t/private", "GET /t/*", "denied", "")
	}
	check(a.Token, "/private/123", 403, "/private/123", "(denied)", "denied", "")
	check(a.Token, "/t/private%2Fslug?ordinary=yes", 204, "/t/private/slug", "GET /t/*", "complete", "alice")
	check(a.Token, "/posts.json", 204, "/posts.json", "GET =/posts.json", "complete", "alice")
	check(a.Token, "/t/limited", 429, "/t/limited", "GET /t/*", "rate_limited", "")
	check(b.Token, "/t/another", 204, "/t/another", "GET /t/*", "complete", "bob")
	if dispatched.Load() != 3 {
		t.Fatalf("dispatches = %d, want 3", dispatched.Load())
	}
}

func TestRelayBrowserHeadersAndRedirectStatuses(t *testing.T) {
	s := testService(t)
	var code atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Set("X-Content-Type-Options", "wrong")
		w.Header().Set("Cache-Control", "public")
		w.Header().Set("Set-Cookie", "danger=1")
		w.Header().Set("Location", "https://third-party.example.test/")
		w.WriteHeader(int(code.Load()))
	})
	c := relayConfig(up.URL)
	c.Routes = append(c.Routes, Route{Name: "legacy", LocalPrefix: "/legacy/", Upstream: up.URL, Enabled: true, Redirects: "refuse"})
	configure(t, s, c, relaySecrets)
	token := caller(t, s, "relay-route", "legacy")
	for _, tc := range []struct{ status, want int }{{200, 200}, {300, 300}, {301, 502}, {302, 502}, {303, 502}, {304, 304}, {307, 502}, {308, 502}} {
		code.Store(int32(tc.status))
		relay := relayRequest(s, token, "GET", "/posts.json", nil, nil)
		if h := relay.Header(); relay.Code != tc.want || h.Get("Content-Security-Policy") != "sandbox" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" || h.Get("Set-Cookie") != "" {
			t.Errorf("relay upstream %d: %d %+v", tc.status, relay.Code, h)
		}
		r := httptest.NewRequest("GET", "/legacy/posts.json", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		legacy := httptest.NewRecorder()
		s.ServeHTTP(legacy, r)
		if legacy.Code != tc.want || legacy.Header().Get("Content-Security-Policy") == "sandbox" || legacy.Header().Get("Cache-Control") == "no-store" {
			t.Errorf("legacy upstream %d: %d %+v", tc.status, legacy.Code, legacy.Header())
		}
	}
}

func TestRelayHistoricalPathFiltersAndExport(t *testing.T) {
	s := testService(t)
	const knownSecret = "upstream/key"
	const heuristicSecret = "ghp_synthetic123456"
	up := relayUpstream(t, s, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	c := relayConfig(up.URL+"/base", "Api-Username")
	c.Routes[0].SetHeaders["X-Internal"] = HeaderRule{Value: new("not-exported-fixed-value")}
	configure(t, s, c, map[string]material{"relay-key": {Value: knownSecret}})
	a := relayClient(t, s, "Alice", "user "+knownSecret)
	path := "/t/topic/" + url.PathEscape(knownSecret) + "/" + a.Token + "/" + heuristicSecret + "?ordinary=not-exported-query"
	w := relayRequest(s, a.Token, "GET", path, strings.NewReader("not-exported-body"), func(req *http.Request) {
		req.Header.Set("Api-Username", "not-exported-spoofed-header")
	})
	if w.Code != 204 {
		t.Fatalf("request failed: %d %s", w.Code, w.Body)
	}
	long := relayRequest(s, a.Token, "GET", "/t/"+strings.Repeat("x", 2050), nil, nil)
	records, _, err := s.store.records(url.Values{"id": {long.Header().Get("X-Term-LLM-Proxy-Request-ID")}}, 1)
	if err != nil || len(records) != 1 || len(records[0].Path) != 2048 {
		t.Fatalf("expected capped path: %d records, error %v", len(records), err)
	}
	cookie, csrf := loginAdmin(t, s)
	for _, endpoint := range []string{"requests?path=%2Frelay%2Ft%2Ftopic&page=1", "requests/export?path=%2Ft%2Ftopic"} {
		rr := adminRequest(s, "GET", endpoint, nil, cookie, csrf)
		resp := proxyResponse[struct{ Requests []Record }](t, rr, 200)
		if len(resp.Requests) != 1 {
			t.Fatalf("%s: want one filtered record: %+v", endpoint, resp)
		}
		r := resp.Requests[0]
		if !r.Relay || r.Path != "/t/topic/[redacted]/[redacted]/[redacted]" || r.Rule != "GET /t/*" || r.Upstream != up.URL || len(r.ClientValues) != 1 || r.ClientValues["Api-Username"] != "user [redacted]" {
			t.Fatalf("%s: unexpected relay history %+v", endpoint, r)
		}
		for _, secret := range []string{knownSecret, a.Token, heuristicSecret, "not-exported-"} {
			if strings.Contains(rr.Body.String(), secret) {
				t.Fatalf("%s: unexpected sensitive data in history", endpoint)
			}
		}
	}
}

func TestLegacyRelayHistoryKeepsRuleWithoutInventingPath(t *testing.T) {
	s := testService(t)
	for _, pattern := range []string{"=/posts.json", "(denied)"} {
		rec := Record{ID: pattern, Method: "GET", Path: pattern, LegacyRelayPath: true}
		if err := s.store.start(t.Context(), &rec); err != nil {
			t.Fatal(err)
		}
		rows, _, err := s.store.records(url.Values{"id": {rec.ID}}, 1)
		want := pattern
		if pattern != "(denied)" {
			want = "GET " + pattern
		}
		if err != nil || len(rows) != 1 || !rows[0].Relay || rows[0].LegacyRelayPath || rows[0].Path != "" || rows[0].Rule != want {
			t.Fatalf("old relay record: %+v, %v", rows, err)
		}
	}
}
