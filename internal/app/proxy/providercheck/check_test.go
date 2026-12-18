package providercheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/pathpolicy"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeResponse(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{"Content-Type": {"application/json"}}
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestCatalogSummaryShapes(t *testing.T) {
	for body, want := range map[string]string{
		`{"models":[{"slug":"gpt-5"},{"name":"models/gemini-2.5-pro"}]}`: "gpt-5,gemini-2.5-pro",
		`{"data":[{"id":"a"}],"has_more":false}`:                         "a",
		`not json`:                                                       "",
		`<html>login</html>`:                                             "",
		`{}`:                                                             "",
		`{"data":[{}]}`:                                                  "",
	} {
		_, sample := CatalogSummary([]byte(body))
		if got := strings.Join(sample, ","); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

func TestEveryProbeIsRelativeAndMatchesProfilePolicy(t *testing.T) {
	wantKinds := map[string]string{
		"anthropic":         KindModels,
		"openai":            KindModels,
		"chatgpt":           KindModels,
		"grok":              KindModels,
		"copilot":           KindModels,
		"gemini":            KindModels,
		"openrouter":        KindKey,
		"xai":               KindModels,
		"venice":            KindModels,
		"nearai":            KindModels,
		"sambanova":         KindModels,
		"obscurify":         KindModels,
		"hopscotch":         KindModels,
		"zen":               KindModels,
		"opencode-go":       KindModels,
		"ollama":            KindModels,
		"vllm":              KindModels,
		"openai-compatible": KindModels,
		"mistral":           KindModels,
		"brave":             KindSearch,
		"exa":               KindSearch,
		"tavily":            KindSearch,
		"perplexity":        KindSearch,
		"parallel":          KindSearch,
		"youcom":            KindSearch,
		"keenable":          KindSearch,
		"sofya":             KindSearch,
		"typesafe":          KindClassification,
		"openai-decisions":  KindClassification,
		"cloudflare-clef":   KindClassification,
		"voyage":            KindEmbeddings,
		"jina":              KindEmbeddings,
		"openai-embeddings": KindEmbeddings,
		"elevenlabs":        KindVoices,
	}

	seen := map[string]bool{}
	for _, prof := range proxyprofile.All() {
		p, ok := ForProfile(prof.ID)
		wantKind, shouldBeTestable := wantKinds[prof.ID]
		if ok != shouldBeTestable {
			t.Errorf("profile %q testable = %v, want %v (probe=%+v)", prof.ID, ok, shouldBeTestable, p)
			continue
		}
		if !ok {
			continue
		}
		seen[prof.ID] = true
		if prof.Parent != "" {
			t.Errorf("companion profile %q must not be probed", prof.ID)
		}
		if p.Path == "" || strings.HasPrefix(p.Path, "/") || strings.Contains(p.Path, "?") {
			t.Errorf("profile %q has non-relative or query-bearing path: %q", prof.ID, p.Path)
		}
		if p.Method != http.MethodGet && p.Method != http.MethodPost {
			t.Errorf("profile %q method = %q, want GET or POST", prof.ID, p.Method)
		}
		if p.Kind != wantKind {
			t.Errorf("profile %q kind = %q, want %q", prof.ID, p.Kind, wantKind)
		}
		if len(prof.Allow) > 0 && !pathpolicy.Allows(prof.Allow, p.Method, "/"+p.Path) {
			t.Errorf("profile %q probe %s /%s denied by profile Allow %v", prof.ID, p.Method, p.Path, prof.Allow)
		}
	}
	for id := range wantKinds {
		if !seen[id] {
			t.Errorf("expected profile %q not found in proxyprofile.All()", id)
		}
	}
	for _, companion := range []string{"chatgpt-backend", "chatgpt-openai", "gemini-live", "grok-bin", "exa-mcp", "jina-reader", "flux"} {
		if _, ok := ForProfile(companion); ok {
			t.Errorf("profile %q must not be probed", companion)
		}
	}
}

func TestModelsProbeAndCatalogRejection(t *testing.T) {
	t.Run("default empty method uses GET and sends probe headers/query", func(t *testing.T) {
		var gotReq *http.Request
		target := Target{
			Route:  "anthropic",
			URL:    mustParseURL(t, "https://api.anthropic.test"),
			Header: http.Header{"x-api-key": {"secret-token"}},
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotReq = r
				return makeResponse(200, `{"data":[{"id":"claude-sonnet-4"},{"id":"claude-opus-4"}]}`, nil), nil
			}),
		}
		p, ok := ForProfile("anthropic")
		if !ok {
			t.Fatal("anthropic probe missing")
		}
		p.Method = "" // Verify empty Method defaults to GET.
		res := Run(context.Background(), target, p, AccountErrors{})
		if !res.OK || res.Models != 2 || res.Message != "Connected — 2 models available" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if gotReq.Method != http.MethodGet || gotReq.URL.Path != "/v1/models" {
			t.Fatalf("unexpected request: %s %s", gotReq.Method, gotReq.URL)
		}
		if gotReq.Header.Get("Anthropic-Version") != "2023-06-01" || gotReq.Header.Get("x-api-key") != "secret-token" {
			t.Fatalf("missing headers: %+v", gotReq.Header)
		}
	})

	t.Run("recognized empty catalog succeeds for ollama", func(t *testing.T) {
		p, _ := ForProfile("ollama")
		target := Target{
			Route: "ollama",
			URL:   mustParseURL(t, "http://127.0.0.1:11434"),
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/tags" {
					t.Errorf("path = %q", r.URL.Path)
				}
				return makeResponse(200, `{"models":[]}`, nil), nil
			}),
		}
		res := Run(context.Background(), target, p, AccountErrors{})
		if !res.OK || res.Models != 0 || res.Message != "Connected — 0 models available" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("rejects 200 HTML, malformed, and empty unrecognized catalogs", func(t *testing.T) {
		p, _ := ForProfile("openai")
		for _, body := range []string{
			``,
			`<html><body>Sign in</body></html>`,
			`not-json`,
			`[]`,
			`null`,
			`{}`,
			`{"status":"ok"}`,
			`{"data":null}`,
			`{"models":"bad"}`,
			`{"data":[{"unrelated":"value"}]}`,
			`{"data":[{"id":"gpt-5"}]}<html>trailing</html>`,
		} {
			target := Target{
				Route: "openai",
				URL:   mustParseURL(t, "https://api.openai.test/v1"),
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return makeResponse(200, body, nil), nil
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{})
			if res.OK || res.Status != 200 || !strings.Contains(res.Message, "Inconclusive") {
				t.Errorf("body %q: got %+v, want OK=false inconclusive", body, res)
			}
		}
	})
}

func TestSearchProbesAllProfiles(t *testing.T) {
	tests := []struct {
		profile  string
		baseURL  string
		authKey  string
		authVal  string
		wantPath string
		respBody string
		wantMsg  string
		checkReq func(t *testing.T, r *http.Request, body []byte, query string)
	}{
		{
			profile:  "brave",
			baseURL:  "https://api.search.brave.test/res/v1",
			authKey:  "X-Subscription-Token",
			authVal:  "brave-secret",
			wantPath: "/res/v1/web/search",
			respBody: `{"web":{"results":[{"title":"Secret Title","url":"https://example.test/secret","description":"Secret Desc"}]}}`,
			wantMsg:  "Connected — search returned 1 result",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				if r.Method != http.MethodGet || len(body) != 0 {
					t.Errorf("brave method=%s body=%q", r.Method, body)
				}
				if r.URL.Query().Get("q") != query || r.URL.Query().Get("count") != "1" {
					t.Errorf("brave query=%q", r.URL.RawQuery)
				}
			},
		},
		{
			profile:  "exa",
			baseURL:  "https://api.exa.test",
			authKey:  "x-api-key",
			authVal:  "exa-secret",
			wantPath: "/search",
			respBody: `{"results":[{"title":"A","url":"https://a.test"},{"title":"B","url":"https://b.test"}]}`,
			wantMsg:  "Connected — search returned 2 results",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode exa body: %v", err)
				}
				if m["query"] != query || m["type"] != "auto" || m["numResults"] != float64(1) {
					t.Errorf("unexpected exa payload: %v", m)
				}
			},
		},
		{
			profile:  "tavily",
			baseURL:  "https://api.tavily.test",
			authKey:  "Authorization",
			authVal:  "Bearer tavily-secret",
			wantPath: "/search",
			respBody: `{"results":[{"title":"A","url":"https://a.test","content":"c"}]}`,
			wantMsg:  "Connected — search returned 1 result",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode tavily body: %v", err)
				}
				if m["query"] != query || m["search_depth"] != "basic" || m["max_results"] != float64(1) || m["topic"] != "general" || m["include_answer"] != false {
					t.Errorf("unexpected tavily payload: %v", m)
				}
			},
		},
		{
			profile:  "perplexity",
			baseURL:  "https://api.perplexity.test",
			authKey:  "Authorization",
			authVal:  "Bearer pplx-secret",
			wantPath: "/search",
			respBody: `{"results":[{"title":"A","url":"https://a.test","snippet":"s"}]}`,
			wantMsg:  "Connected — search returned 1 result",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode perplexity body: %v", err)
				}
				if m["query"] != query || m["max_results"] != float64(1) {
					t.Errorf("unexpected perplexity payload: %v", m)
				}
			},
		},
		{
			profile:  "parallel",
			baseURL:  "https://api.parallel.test/v1",
			authKey:  "x-api-key",
			authVal:  "parallel-secret",
			wantPath: "/v1/search",
			respBody: `{"results":[{"title":"A","url":"https://a.test","excerpts":["e"]}]}`,
			wantMsg:  "Connected — search returned 1 result",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m struct {
					SearchQueries    []string `json:"search_queries"`
					Mode             string   `json:"mode"`
					AdvancedSettings struct {
						MaxResults int `json:"max_results"`
					} `json:"advanced_settings"`
				}
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode parallel body: %v", err)
				}
				if len(m.SearchQueries) != 1 || m.SearchQueries[0] != query || m.Mode != "basic" || m.AdvancedSettings.MaxResults != 1 {
					t.Errorf("unexpected parallel payload: %+v", m)
				}
			},
		},
		{
			profile:  "youcom",
			baseURL:  "https://ydc-index.test/v1",
			authKey:  "X-API-Key",
			authVal:  "youcom-secret",
			wantPath: "/v1/search",
			respBody: `{"results":{"web":[{"title":"W","url":"https://w.test"}],"news":[{"title":"N","url":"https://n.test"}]}}`,
			wantMsg:  "Connected — search returned 2 results",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				if !strings.Contains(r.Header.Get("User-Agent"), "youdotcom-integration") {
					t.Errorf("missing You.com User-Agent: %q", r.Header.Get("User-Agent"))
				}
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode youcom body: %v", err)
				}
				if m["query"] != query || m["count"] != float64(1) {
					t.Errorf("unexpected youcom payload: %v", m)
				}
			},
		},
		{
			profile:  "keenable",
			baseURL:  "https://api.keenable.test/v1",
			authKey:  "X-API-Key",
			authVal:  "keenable-secret",
			wantPath: "/v1/search",
			respBody: `{"results":[{"title":"K","url":"https://k.test","snippet":"s"}]}`,
			wantMsg:  "Connected — search returned 1 result",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode keenable body: %v", err)
				}
				if m["query"] != query || m["max_results"] != float64(1) {
					t.Errorf("unexpected keenable payload: %v", m)
				}
			},
		},
		{
			profile:  "sofya",
			baseURL:  "https://sofya.test/v1",
			authKey:  "Authorization",
			authVal:  "Bearer sofya-secret",
			wantPath: "/v1/search",
			respBody: `{"results":[]}`,
			wantMsg:  "Connected — search returned 0 results",
			checkReq: func(t *testing.T, r *http.Request, body []byte, query string) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					t.Fatalf("decode sofya body: %v", err)
				}
				if m["query"] != query || m["search_depth"] != "snippets" || m["max_results"] != float64(1) {
					t.Errorf("unexpected sofya payload: %v", m)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.profile, func(t *testing.T) {
			p, ok := ForProfile(tc.profile)
			if !ok {
				t.Fatalf("ForProfile(%q) = false", tc.profile)
			}
			customQuery := "custom-secret-query-marker"
			p.Input = customQuery
			target := Target{
				Route:  tc.profile,
				URL:    mustParseURL(t, tc.baseURL),
				Header: http.Header{tc.authKey: {tc.authVal}},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != tc.wantPath {
						t.Errorf("path = %q, want %q", r.URL.Path, tc.wantPath)
					}
					if r.Header.Get(tc.authKey) != tc.authVal {
						t.Errorf("auth header %s = %q, want %q", tc.authKey, r.Header.Get(tc.authKey), tc.authVal)
					}
					var body []byte
					if r.Body != nil {
						body, _ = io.ReadAll(r.Body)
					}
					tc.checkReq(t, r, body, customQuery)
					return makeResponse(200, tc.respBody, nil), nil
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{})
			if !res.OK || res.Status != 200 || res.Message != tc.wantMsg || len(res.Sample) != 0 || res.Models != 0 {
				t.Fatalf("unexpected result: %+v", res)
			}
			raw, _ := json.Marshal(res)
			for _, leaked := range []string{customQuery, tc.authVal, "Secret Title", "Secret Desc"} {
				if strings.Contains(string(raw), leaked) {
					t.Fatalf("result leaked %q: %s", leaked, raw)
				}
			}

			// Verify malformed / HTML / empty object responses are rejected.
			for _, bad := range []string{`<html>ok</html>`, `{}`, `{"status":"ok"}`, `{"results":null}`} {
				badTarget := target
				badTarget.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return makeResponse(200, bad, nil), nil
				})
				badRes := Run(context.Background(), badTarget, p, AccountErrors{})
				if badRes.OK || !strings.Contains(badRes.Message, "Inconclusive") {
					t.Errorf("%s bad body %q: got %+v", tc.profile, bad, badRes)
				}
			}
		})
	}
}

func TestClassifierProbesAllThreeBackends(t *testing.T) {
	tests := []struct {
		profile     string
		baseURL     string
		wantPath    string
		wantModel   string
		respBody    string
		wantMsg     string
		badBodies   []string
		verifyInput func(t *testing.T, body []byte, wantInput string)
	}{
		{
			profile:   "typesafe",
			baseURL:   "https://api.typesafe.test",
			wantPath:  "/v1/systemone",
			wantModel: config.DefaultTypeSafeModel,
			respBody:  `{"model":"jev-latest","answers":{"category":{"type":"choice","choice":"Billing","probabilities":{"Billing":0.96,"Technical":0.04}}}}`,
			wantMsg:   "Connected — classified as Billing (96%)",
			badBodies: []string{
				`<html>login</html>`,
				`{}`,
				`{"model":"jev-latest","answers":{}}`,
				`{"model":"jev-latest","answers":{"category":{"type":"choice","choice":"ArbitraryLeakedValue"}}}`,
			},
			verifyInput: func(t *testing.T, body []byte, wantInput string) {
				var wire struct {
					Model     string `json:"model"`
					State     string `json:"state"`
					Questions map[string]struct {
						Type     string            `json:"type"`
						Criteria map[string]string `json:"criteria"`
					} `json:"questions"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatalf("decode typesafe wire: %v", err)
				}
				if wire.Model != config.DefaultTypeSafeModel || wire.State != wantInput {
					t.Errorf("typesafe model=%q state=%q", wire.Model, wire.State)
				}
				q := wire.Questions["category"]
				if q.Type != "choice" || q.Criteria["Billing"] == "" || q.Criteria["Technical"] == "" {
					t.Errorf("typesafe question=%+v", q)
				}
			},
		},
		{
			profile:   "openai-decisions",
			baseURL:   "https://api.openai.test/v1",
			wantPath:  "/v1/decisions",
			wantModel: "gpt-6-luna",
			respBody:  `{"model":"gpt-6-luna","answers":[{"type":"choice","name":"category","choice":"Technical","probabilities":[{"value":"Billing","probability":0.12},{"value":"Technical","probability":0.88}]}]}`,
			wantMsg:   "Connected — classified as Technical (88%)",
			badBodies: []string{
				`<html>login</html>`,
				`{}`,
				`{"model":"gpt-6-luna","answers":[{"type":"refusal","name":"category","refusal":"secret upstream refusal"}]}`,
				`{"model":"gpt-6-luna","answers":[{"type":"choice","name":"category","choice":"OtherChoice"}]}`,
			},
			verifyInput: func(t *testing.T, body []byte, wantInput string) {
				var wire struct {
					Model     string `json:"model"`
					Input     string `json:"input"`
					Questions []struct {
						Type    string `json:"type"`
						Name    string `json:"name"`
						Choices []struct {
							Value string `json:"value"`
						} `json:"choices"`
					} `json:"questions"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatalf("decode openai decisions wire: %v", err)
				}
				if wire.Model != "gpt-6-luna" || wire.Input != wantInput || len(wire.Questions) != 1 {
					t.Errorf("openai wire=%+v", wire)
				}
				if wire.Questions[0].Type != "choice" || len(wire.Questions[0].Choices) != 2 ||
					wire.Questions[0].Choices[0].Value != "Billing" || wire.Questions[0].Choices[1].Value != "Technical" {
					t.Errorf("openai choices=%+v", wire.Questions[0])
				}
			},
		},
		{
			profile:   "cloudflare-clef",
			baseURL:   "https://api.cloudflare.test/client/v4/accounts/acct123/ai/run",
			wantPath:  "/client/v4/accounts/acct123/ai/run/@cf/cloudflare/clef",
			wantModel: "clef",
			respBody:  `{"success":true,"result":{"model":"clef","answers":{"category":{"type":"choice","choice":"Billing"}}}}`,
			wantMsg:   "Connected — classified as Billing",
			badBodies: []string{
				`<html>login</html>`,
				`{}`,
				`{"success":false,"errors":[{"code":1000,"message":"secret upstream error"}]}`,
				`{"success":true,"result":{"model":"clef","answers":{"category":{"type":"choice","choice":"LeakedChoice"}}}}`,
			},
			verifyInput: func(t *testing.T, body []byte, wantInput string) {
				var wire struct {
					Model     string `json:"model"`
					State     string `json:"state"`
					Questions map[string]struct {
						Type     string            `json:"type"`
						Criteria map[string]string `json:"criteria"`
					} `json:"questions"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatalf("decode cloudflare wire: %v", err)
				}
				if wire.Model != "clef" || wire.State != wantInput {
					t.Errorf("cloudflare model=%q state=%q", wire.Model, wire.State)
				}
				q := wire.Questions["category"]
				if q.Type != "choice" || q.Criteria["Billing"] == "" || q.Criteria["Technical"] == "" {
					t.Errorf("cloudflare question=%+v", q)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.profile, func(t *testing.T) {
			p, ok := ForProfile(tc.profile)
			if !ok {
				t.Fatalf("ForProfile(%q) = false", tc.profile)
			}
			if p.Input != "My invoice is incorrect" {
				t.Fatalf("default input = %q, want %q", p.Input, "My invoice is incorrect")
			}

			// Default input when cleared by handler.
			pDefault := p
			pDefault.Input = ""
			target := Target{
				Route:  tc.profile,
				URL:    mustParseURL(t, tc.baseURL),
				Header: http.Header{"Authorization": {"Bearer secret-classify-key"}},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost || r.URL.Path != tc.wantPath {
						t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, tc.wantPath)
					}
					if r.Header.Get("Authorization") != "Bearer secret-classify-key" {
						t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
					}
					body, _ := io.ReadAll(r.Body)
					tc.verifyInput(t, body, "My invoice is incorrect")
					return makeResponse(200, tc.respBody, nil), nil
				}),
			}
			res := Run(context.Background(), target, pDefault, AccountErrors{})
			if !res.OK || res.Status != 200 || res.Message != tc.wantMsg {
				t.Fatalf("default classify result = %+v, want OK message %q", res, tc.wantMsg)
			}

			// Custom editable input is forwarded and never echoed.
			pCustom := p
			pCustom.Input = "Secret editable input: server crashes on startup"
			target.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				tc.verifyInput(t, body, pCustom.Input)
				return makeResponse(200, tc.respBody, nil), nil
			})
			res = Run(context.Background(), target, pCustom, AccountErrors{})
			if !res.OK {
				t.Fatalf("custom classify result = %+v", res)
			}
			raw, _ := json.Marshal(res)
			if strings.Contains(string(raw), "Secret editable input") || strings.Contains(string(raw), "secret-classify-key") {
				t.Fatalf("classify result leaked sensitive data: %s", raw)
			}

			// Invalid/malformed/unexpected choice responses are rejected safely.
			for _, bad := range tc.badBodies {
				target.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return makeResponse(200, bad, nil), nil
				})
				badRes := Run(context.Background(), target, pCustom, AccountErrors{})
				if badRes.OK || !strings.Contains(badRes.Message, "Inconclusive") {
					t.Errorf("%s bad body %q: got %+v", tc.profile, bad, badRes)
				}
				badRaw, _ := json.Marshal(badRes)
				for _, secret := range []string{"ArbitraryLeakedValue", "secret upstream", "LeakedChoice", "OtherChoice", "Secret editable input"} {
					if strings.Contains(string(badRaw), secret) {
						t.Errorf("%s error result leaked %q: %s", tc.profile, secret, badRaw)
					}
				}
			}
		})
	}
}

func TestEmbeddingsProbes(t *testing.T) {
	tests := []struct {
		profile   string
		baseURL   string
		wantModel string
		wantNorm  bool
	}{
		{"voyage", "https://api.voyageai.test/v1", config.DefaultEmbedVoyageModel, false},
		{"jina", "https://api.jina.test/v1", config.DefaultEmbedJinaModel, true},
		{"openai-embeddings", "https://tei.test/v1", "Qwen/Qwen3-Embedding-8B", false},
	}
	for _, tc := range tests {
		t.Run(tc.profile, func(t *testing.T) {
			p, ok := ForProfile(tc.profile)
			if !ok {
				t.Fatalf("ForProfile(%q) = false", tc.profile)
			}
			if tc.profile == "openai-embeddings" {
				p = p.WithClient(&proxyprofile.ClientProviderConfig{Model: tc.wantModel})
			}
			target := Target{
				Route:  tc.profile,
				URL:    mustParseURL(t, tc.baseURL),
				Header: http.Header{"Authorization": {"Bearer embed-secret"}},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
						t.Errorf("request = %s %s", r.Method, r.URL.Path)
					}
					var payload map[string]any
					body, _ := io.ReadAll(r.Body)
					if err := json.Unmarshal(body, &payload); err != nil {
						t.Fatalf("decode body: %v", err)
					}
					if payload["model"] != tc.wantModel {
						t.Errorf("model = %v, want %s", payload["model"], tc.wantModel)
					}
					if tc.wantNorm && payload["normalized"] != true {
						t.Errorf("jina normalized = %v, want true", payload["normalized"])
					}
					return makeResponse(200, `{"model":"`+tc.wantModel+`","data":[{"index":0,"embedding":[0.1,0.2,0.3]}]}`, nil), nil
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{})
			if !res.OK || res.Message != "Connected — returned 3-dimensional embedding" {
				t.Fatalf("unexpected embeddings result: %+v", res)
			}

			for _, bad := range []string{`<html>err</html>`, `{}`, `{"data":[]}`, `{"data":[{"embedding":[]}]}`, `{"data":null}`} {
				target.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return makeResponse(200, bad, nil), nil
				})
				badRes := Run(context.Background(), target, p, AccountErrors{})
				if badRes.OK || !strings.Contains(badRes.Message, "Inconclusive") {
					t.Errorf("%s bad body %q: got %+v", tc.profile, bad, badRes)
				}
			}
		})
	}
}

func TestElevenLabsVoicesProbe(t *testing.T) {
	p, ok := ForProfile("elevenlabs")
	if !ok {
		t.Fatal("ForProfile(elevenlabs) = false")
	}
	target := Target{
		Route:  "elevenlabs",
		URL:    mustParseURL(t, "https://api.elevenlabs.test"),
		Header: http.Header{"xi-api-key": {"el-secret"}},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Path != "/v2/voices" || r.Header.Get("xi-api-key") != "el-secret" {
				t.Errorf("unexpected request: %s %s headers=%+v", r.Method, r.URL.Path, r.Header)
			}
			return makeResponse(200, `{"voices":[{"voice_id":"v1","name":"PrivateVoiceName"},{"voice_id":"v2","name":"AnotherVoice"}]}`, nil), nil
		}),
	}
	res := Run(context.Background(), target, p, AccountErrors{})
	if !res.OK || res.Message != "Connected — 2 voices available" || len(res.Sample) != 0 {
		t.Fatalf("unexpected voices result: %+v", res)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "PrivateVoiceName") || strings.Contains(string(raw), "el-secret") {
		t.Fatalf("voices result leaked private data: %s", raw)
	}

	for _, bad := range []string{`<html>ok</html>`, `{}`, `{"voices":null}`, `{"voices":[{}]}`} {
		target.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return makeResponse(200, bad, nil), nil
		})
		badRes := Run(context.Background(), target, p, AccountErrors{})
		if badRes.OK || !strings.Contains(badRes.Message, "Inconclusive") {
			t.Errorf("elevenlabs bad body %q: got %+v", bad, badRes)
		}
	}
}

func TestSecurityInvariantsNoRedirectsRetriesLeaksOrEnvFallbacks(t *testing.T) {
	t.Run("no redirects and no retries", func(t *testing.T) {
		p, _ := ForProfile("exa")
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusTooManyRequests, http.StatusInternalServerError} {
			var calls atomic.Int32
			target := Target{
				Route:  "exa",
				URL:    mustParseURL(t, "https://api.exa.test"),
				Header: http.Header{"x-api-key": {"secret-key"}},
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					hdr := http.Header{
						"Location":     {"https://evil.example/steal"},
						"X-Debug-Leak": {"secret-header-value"},
					}
					return makeResponse(status, `{"error":"secret-upstream-error-body"}`, hdr), nil
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{})
			if res.OK || res.Status != status || calls.Load() != 1 {
				t.Fatalf("status %d: calls=%d res=%+v", status, calls.Load(), res)
			}
			raw, _ := json.Marshal(res)
			for _, forbidden := range []string{"secret-key", "secret-upstream-error-body", "secret-header-value", "evil.example"} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("status %d leaked %q: %s", status, forbidden, raw)
				}
			}
		}
	})

	t.Run("bounded response rejects oversized 200 body", func(t *testing.T) {
		p, _ := ForProfile("openai")
		big := bytes.Repeat([]byte("a"), maxReply+16)
		target := Target{
			Route: "openai",
			URL:   mustParseURL(t, "https://api.openai.test/v1"),
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(big)),
				}, nil
			}),
		}
		res := Run(context.Background(), target, p, AccountErrors{})
		if res.OK || res.Status != 200 {
			t.Fatalf("oversized response should fail: %+v", res)
		}
	})

	t.Run("no env fallbacks", func(t *testing.T) {
		envSecrets := map[string]string{
			"EXA_API_KEY":           "env-exa-secret",
			"BRAVE_API_KEY":         "env-brave-secret",
			"TAVILY_API_KEY":        "env-tavily-secret",
			"TYPESAFE_API_KEY":      "env-typesafe-secret",
			"OPENAI_API_KEY":        "env-openai-secret",
			"CLOUDFLARE_API_TOKEN":  "env-cf-secret",
			"CLOUDFLARE_ACCOUNT_ID": "envcfacct",
			"VOYAGE_API_KEY":        "env-voyage-secret",
			"JINA_API_KEY":          "env-jina-secret",
			"ELEVENLABS_API_KEY":    "env-el-secret",
		}
		for k, v := range envSecrets {
			t.Setenv(k, v)
		}
		for _, profile := range []string{"exa", "brave", "typesafe", "openai-decisions", "cloudflare-clef", "voyage", "jina", "elevenlabs"} {
			p, _ := ForProfile(profile)
			target := Target{
				Route: profile,
				URL:   mustParseURL(t, "https://route.test"),
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					rawURL := r.URL.String()
					for _, secret := range envSecrets {
						if strings.Contains(rawURL, secret) {
							t.Errorf("%s URL used env secret %q", profile, secret)
						}
						for _, vals := range r.Header {
							for _, val := range vals {
								if strings.Contains(val, secret) {
									t.Errorf("%s header used env secret %q", profile, secret)
								}
							}
						}
					}
					return makeResponse(401, `{}`, nil), nil
				}),
			}
			Run(context.Background(), target, p, AccountErrors{})
		}
	})

	t.Run("input validation rejects invalid or oversized input before roundtrip", func(t *testing.T) {
		for _, tc := range []struct {
			profile string
			input   string
		}{
			{"brave", strings.Repeat("a", maxSearchInputRunes+1)},
			{"exa", "line1\nline2"},
			{"typesafe", strings.Repeat("x", maxTextInputRunes+1)},
			{"typesafe", string([]byte{0xff, 0xfe})},
			{"openai-decisions", "bad\x00nul"},
			{"voyage", strings.Repeat("é", 600)}, // 1200 bytes > 1024 byte limit
		} {
			p, _ := ForProfile(tc.profile)
			p.Input = tc.input
			called := false
			target := Target{
				Route: tc.profile,
				URL:   mustParseURL(t, "https://route.test"),
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					called = true
					return makeResponse(200, `{}`, nil), nil
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{})
			if called || res.OK || res.Message == "" {
				t.Errorf("%s input len=%d: called=%v res=%+v", tc.profile, len(tc.input), called, res)
			}
		}
	})

	t.Run("header precedence and query preservation", func(t *testing.T) {
		p, _ := ForProfile("brave")
		p.Query = "safesearch=strict"
		p.Header = http.Header{
			"X-Subscription-Token": {"probe-should-not-win"},
			"X-Probe-Only":         {"yes"},
		}
		var gotReq *http.Request
		target := Target{
			Route:  "brave",
			URL:    mustParseURL(t, "https://api.search.brave.test/res/v1?extra=1"),
			Header: http.Header{"x-subscription-token": {"target-credential"}},
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotReq = r
				return makeResponse(200, `{"web":{"results":[]}}`, nil), nil
			}),
		}
		res := Run(context.Background(), target, p, AccountErrors{})
		if !res.OK {
			t.Fatalf("unexpected res: %+v", res)
		}
		if gotReq.Header.Get("X-Subscription-Token") != "target-credential" {
			t.Fatalf("target header overwritten: %+v", gotReq.Header)
		}
		if gotReq.Header.Get("X-Probe-Only") != "yes" {
			t.Fatalf("probe header dropped: %+v", gotReq.Header)
		}
		q := gotReq.URL.Query()
		if q.Get("extra") != "1" || q.Get("safesearch") != "strict" || q.Get("q") != defaultSearchQuery || q.Get("count") != "1" {
			t.Fatalf("unexpected query: %q", gotReq.URL.RawQuery)
		}
	})

	t.Run("account custody errors and nil target safety", func(t *testing.T) {
		unavail := errors.New("unavail")
		limited := errors.New("limited")
		p, _ := ForProfile("openai")
		for _, tc := range []struct {
			err  error
			want string
		}{
			{unavail, "not signed in"},
			{limited, "recently failed to refresh"},
			{context.DeadlineExceeded, "Timed out"},
			{errors.New("secret dial error with token"), "Could not reach"},
		} {
			target := Target{
				Route: "openai",
				URL:   mustParseURL(t, "https://api.openai.test/v1"),
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, tc.err
				}),
			}
			res := Run(context.Background(), target, p, AccountErrors{Unavailable: unavail, Limited: limited})
			if res.OK || !strings.Contains(res.Message, tc.want) || strings.Contains(res.Message, "secret dial error") {
				t.Errorf("err %v: got %+v", tc.err, res)
			}
		}
		if res := Run(context.Background(), Target{Route: "nil"}, p, AccountErrors{}); res.OK || res.Message == "" {
			t.Fatalf("nil URL/transport should fail cleanly: %+v", res)
		}
	})
}

func TestOpenRouterChecksTheKeyNotThePublicCatalog(t *testing.T) {
	probe, ok := ForProfile("openrouter")
	if !ok {
		t.Fatal("no OpenRouter check")
	}
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"data":[{"id":"public-model"}]}`, false},
		{`{"data":{"is_management_key":true,"usage":1}}`, false},
		{`{"data":{"label":"private-label","is_management_key":false,"usage":1}}`, true},
	} {
		target := Target{URL: mustParseURL(t, "https://router.test/api/v1"), Header: http.Header{"Authorization": {"Bearer example"}}, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/api/v1/key" || r.Header.Get("Authorization") != "Bearer example" {
				t.Error("expected authenticated key lookup")
			}
			return makeResponse(200, tc.body, nil), nil
		})}
		got := Run(t.Context(), target, probe, AccountErrors{})
		if got.OK != tc.ok || strings.Contains(got.Message, "private-label") {
			t.Errorf("key check: %+v", got)
		}
	}
}
