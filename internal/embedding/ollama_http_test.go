package embedding

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestOllamaEmbedGatewayHeaders(t *testing.T) {
	for _, tc := range []struct{ name, key, auth string }{
		{"header only", "", ""},
		{"native bearer", "gateway-key", "Bearer gateway-key"},
		{"delegated", "unused-upstream-key", "Bearer caller-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delegated := tc.name == "delegated"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/gateway/api/embed" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				tenant := "gateway-tenant"
				if delegated {
					tenant = ""
					if r.Header.Get("X-Term-LLM-Proxy-App") != "term-llm" {
						t.Error("proxy attribution missing")
					}
				}
				if r.Header.Get("Authorization") != tc.auth || r.Header.Get("X-Tenant") != tenant || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected authorization, tenant header, or content type")
				}
				if r.Header.Get("Accept") != "" || r.Header.Get("X-Invalid") != "" {
					t.Error("unexpected protocol or invalid header on embedding request")
				}
				var req ollamaEmbedRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != ollamaDefaultModel || !reflect.DeepEqual(req.Input, []string{"hello", "world"}) {
					t.Errorf("unexpected embedding request: %#v, %v", req, err)
				}
				fmt.Fprintf(w, `{"model":%q,"embeddings":[[1,2],[3,4]]}`, req.Model)
			}))
			defer srv.Close()

			root := srv.URL + "/gateway/"
			if delegated {
				if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: "ollama", Token: "caller-token"}}); err != nil {
					t.Fatal(err)
				}
			}
			headers := map[string]string{
				"x-tenant": "gateway-tenant", "authorization": "forged", "content-type": "forged",
				"accept": "forged", "x-invalid": "bad\r\nvalue",
			}
			p := NewOllamaProvider(root, OllamaOptions{APIKey: tc.key, Headers: headers})
			headers["x-tenant"] = "changed"
			result, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello", "world"}})
			if err != nil {
				t.Fatal(err)
			}
			if result.Dimensions != 2 || len(result.Embeddings) != 2 || result.Embeddings[1].Text != "world" {
				t.Fatalf("unexpected embeddings: %#v", result)
			}
		})
	}
}

func TestOllamaEmbedRedirectCannotEscapeGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/api/embed":
			http.Redirect(w, r, "/outside/api/embed", http.StatusTemporaryRedirect)
		default:
			t.Error("credentialed redirect escaped the gateway")
			fmt.Fprint(w, `{"embeddings":[[1]]}`)
		}
	}))
	defer srv.Close()
	p := NewOllamaProvider(srv.URL+"/gateway", OllamaOptions{APIKey: "gateway-key", Headers: map[string]string{"X-Tenant": "gateway-tenant"}})
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err == nil {
		t.Fatal("expected redirect to be rejected")
	}
}
