package serve

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/widgets"
)

func TestWebPasskeyAuthenticationBoundary(t *testing.T) {
	runtime := newTestPasskeyHub(t, "/ui").passkey
	auth := browserauth.NewWebHandler(runtime)
	server := &serveServer{cfg: serveServerConfig{ui: true, requireAuth: true, token: "must-not-work", basePath: "/ui"}, browserAuth: auth}
	server.widgetEndpoints.Manager = widgets.NewManager(t.TempDir(), "/ui")
	handler := server.httpHandler()
	issued, err := runtime.Sessions.Create("credential")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, method, cookie, origin, fetchSite string
		want                                          int
	}{
		{name: "anonymous API", path: "/v1/models", want: 401},
		{name: "legacy bearer", path: "/v1/models", cookie: "term_llm_token", want: 401},
		{name: "Hub cookie", path: "/api/auth/session", cookie: browserauth.SessionCookieName, want: 401},
		{name: "Web session", path: "/api/auth/session", cookie: "term_llm_web_session", want: 200},
		{name: "security page", path: "/auth/security", cookie: "term_llm_web_session", want: 200},
		{name: "OAuth GET verifies state", path: "/v1/mcp/oauth/callback", want: 400},
		{name: "OAuth POST protected", path: "/v1/mcp/oauth/callback", method: "POST", want: 401},
		{name: "CSP report sink public", path: "/v1/csp-report", method: "POST", want: 204},
		{name: "CSP report GET protected", path: "/v1/csp-report", want: 401},
		{name: "widget cookie mutation reaches proxy", path: "/widgets/absent/", method: "POST", cookie: "term_llm_web_session", origin: runtime.Endpoint.Origin, want: 404},
		{name: "widget cross-origin denied", path: "/widgets/absent/", method: "POST", cookie: "term_llm_web_session", origin: "null", want: 403},
		{name: "OPTIONS never forwarded", path: "/widgets/example/", method: "OPTIONS", want: 405},
		{name: "chat asset protected", path: "/" + uiBuildAsset(t, "dist/app.js"), want: 401},
		{name: "auth CSS public", path: "/dist/hub.css", want: 200},
		{name: "health", path: "/healthz", want: 200},
		{name: "setup", path: "/auth/setup", want: 200},
		{name: "auth asset", path: "/dist/hub.js", want: 200},
		{name: "Hub connect not public", path: "/api/connect", want: 401},
		{name: "Hub registration not public", path: "/api/register-node", method: "POST", want: 401},
		{name: "missing origin", path: "/api/auth/sessions/revoke-others", method: "POST", cookie: "term_llm_web_session", want: 403},
		{name: "cross origin", path: "/v1/responses", method: "POST", cookie: "term_llm_web_session", origin: "https://evil.example", want: 403},
		{name: "same site attack", path: "/v1/responses", method: "POST", cookie: "term_llm_web_session", origin: runtime.Endpoint.Origin, fetchSite: "same-site", want: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = "GET"
			}
			r := httptest.NewRequest(method, "http://localhost:8090/ui"+tc.path, strings.NewReader(`{}`))
			r.Header.Set("Authorization", "Bearer must-not-work")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: tc.cookie, Value: issued.Token})
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
	nav := httptest.NewRequest("GET", "http://localhost:8090/ui/", nil)
	nav.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, nav)
	if w.Code != 303 || w.Header().Get("Location") != "/ui/auth/setup" {
		t.Fatalf("navigation=%d %s", w.Code, w.Header().Get("Location"))
	}
	// A valid Web cookie is accepted without a bearer header by existing API wrappers.
	called := false
	guarded := auth.Auth(server.auth(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(204) }))
	r := httptest.NewRequest("POST", "http://localhost:8090/v1/responses", nil)
	r.Header.Set("Origin", runtime.Endpoint.Origin)
	r.AddCookie(&http.Cookie{Name: "term_llm_web_session", Value: issued.Token})
	guarded.ServeHTTP(httptest.NewRecorder(), r)
	if !called {
		t.Fatal("valid cookie did not reach Web handler")
	}
}

func TestWebPasskeyModeValidation(t *testing.T) {
	opts := Options{BasePath: "/ui"}
	t.Setenv("TERM_LLM_SERVE_TOKEN", "")
	opts.Token = ""
	opts.PublicURL = "http://localhost:8080/ui/"
	endpoint, err := resolveWebPasskeyEndpoint(false, opts)
	if err != nil || endpoint.BasePath != "/ui" {
		t.Fatalf("endpoint=%+v err=%v", endpoint, err)
	}
	opts.Token = "explicit"
	if _, err := resolveWebPasskeyEndpoint(false, opts); err == nil {
		t.Fatal("accepted bearer compatibility")
	}
	opts.Token = ""
	opts.PublicURL = "http://127.0.0.1:8080/ui/"
	if _, err := resolveWebPasskeyEndpoint(false, opts); err == nil {
		t.Fatal("accepted loopback IP")
	}
	mode, err := resolveServeAuthMode(true, "passkey", false, false)
	if err != nil || mode != "passkey" {
		t.Fatalf("mode=%s err=%v", mode, err)
	}
	if _, err := resolveServeAuthMode(true, "passkey", true, true); err == nil {
		t.Fatal("accepted conflicting no-auth")
	}
}

func TestWebPasskeyMountAndReturnPaths(t *testing.T) {
	auth := browserauth.NewWebHandler(newTestPasskeyHub(t, "/ui").passkey)
	for _, tc := range []struct {
		path  string
		valid bool
	}{{"", true}, {"/ui", true}, {"/ui/", true}, {"/chat", false}} {
		if err := validateWebPasskeyConfigPath(false, auth.Runtime().Endpoint, tc.path); (err == nil) != tc.valid {
			t.Errorf("config path %q: %v", tc.path, err)
		}
	}
	for _, raw := range []string{"https://evil.example/", "//evil.example/", "/hub/private", "/ui/../private"} {
		if got := auth.Runtime().Endpoint.SafeReturnPath(raw); got != "/ui/" {
			t.Errorf("unsafe return %q: %q", raw, got)
		}
	}
	_, credential := hubTestAssertionCredential(t)
	if _, err := auth.Runtime().Store.CommitFirstCredential(credential, "Local key"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "http://backend/session?x=1", nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	w := httptest.NewRecorder()
	auth.Auth(http.NotFoundHandler()).ServeHTTP(w, r)
	if got := w.Header().Get("Location"); w.Code != http.StatusSeeOther || got != "/ui/auth/login?return=%2Fui%2Fsession" {
		t.Errorf("login redirect lost path or retained request query: %d %s", w.Code, got)
	}
}

func TestWebPasskeyCookieAndLegacyCleanup(t *testing.T) {
	auth := browserauth.NewWebHandler(newTestPasskeyHub(t, "/ui").passkey)
	issued, err := auth.Runtime().Sessions.Create("credential")
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	auth.SetSessionCookie(w, issued)
	c := w.Result().Cookies()[0]
	if c.Name != "term_llm_web_session" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui/" {
		t.Fatalf("cookie=%+v", c)
	}
	auth.Runtime().Endpoint.Secure = true
	w = httptest.NewRecorder()
	auth.SetSessionCookie(w, issued)
	if !w.Result().Cookies()[0].Secure {
		t.Fatal("HTTPS cookie not Secure")
	}
	r := httptest.NewRequest("GET", "http://localhost/ui/", nil)
	r.AddCookie(&http.Cookie{Name: "term_llm_token", Value: "stale"})
	w = httptest.NewRecorder()
	auth.Auth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("legacy token authenticated") })).ServeHTTP(w, r)
	cleared := false
	for _, c := range w.Result().Cookies() {
		if c.Name == "term_llm_token" && c.Path == "/ui" && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("legacy cookie was not expired at its original path")
	}
}

func TestWebPasskeyUnsupportedTransports(t *testing.T) {
	t.Setenv("TERM_LLM_SERVE_TOKEN", "")
	for _, tc := range []struct {
		name  string
		setup func(*Options)
	}{
		{"reverse case and whitespace", func(opts *Options) { opts.HubConnect = " Reverse " }},
		{"Hub URL", func(opts *Options) { opts.HubURL = "https://hub.example/" }},
		{"registration", func(opts *Options) { opts.HubRegister = true }},
		{"CORS", func(opts *Options) { opts.CORSOrigins = []string{"https://other.example"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{BasePath: "/ui"}
			opts.PublicURL = "http://localhost:8080/ui/"
			opts.Token = ""
			opts.HubConnect = "direct"
			opts.HubURL = ""
			opts.HubRegister = false
			opts.CORSOrigins = nil
			tc.setup(&opts)
			if _, err := resolveWebPasskeyEndpoint(false, opts); err == nil {
				t.Fatal("accepted incompatible transport")
			}
		})
	}
}
