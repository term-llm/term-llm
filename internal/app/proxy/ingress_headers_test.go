package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChatGPTForwardDropsInheritedCloudflareHeaders(t *testing.T) {
	ingress := http.Header{
		"Cf-Connecting-Ip":        {"192.0.2.1"},
		"Cf-Ray":                  {"fixture-ingress-ray"},
		"Cf-Visitor":              {`{"scheme":"https"}`},
		"Cf-Access-Jwt-Assertion": {"synthetic-ingress-assertion"},
		"X-Cf-Internal":           {"synthetic-edge-header"},
		"True-Client-Ip":          {"192.0.2.1"},
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/models" || r.URL.RawQuery != "client_version=0.167.0" {
			t.Errorf("unexpected upstream target: %s %s", r.Method, r.URL)
		}
		for name := range ingress {
			if len(r.Header.Values(name)) != 0 {
				t.Errorf("ingress header %s forwarded to provider", name)
			}
		}
		for name, want := range map[string]string{
			"Authorization":       "Bearer synthetic-old-access",
			"ChatGPT-Account-ID":  "synthetic-account-id",
			"CDN-Loop":            "cloudflare",
			"Cf-Access-Client-Id": "configured-upstream-client",
			"Accept":              "application/json",
		} {
			if got := r.Header.Values(name); len(got) != 1 || got[0] != want {
				t.Errorf("incorrect upstream header %s", name)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	s := testService(t)
	testAccount(t, s, "chatgpt", up, false)
	r := accountRoute(up.URL)
	r.Provider, r.Profile = "chatgpt", "chatgpt"
	r.Allow = []string{"GET /models"}
	r.SetHeaders = map[string]HeaderRule{"Cf-Access-Client-Id": {Value: new("configured-upstream-client")}}
	token := configureAccount(t, s, r)
	req := httptest.NewRequest(http.MethodGet, "/account/models?client_version=0.167.0", nil)
	req.Header = ingress.Clone()
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("CDN-Loop", "cloudflare")
	req.Header.Set("Cf-Access-Client-Id", "supplied-by-client")
	req.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("catalog: HTTP %d", w.Code)
	}
}
