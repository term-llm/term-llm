package responsesproviders

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
)

// A trimmed copy of a live 2026-08-01 /models reply.
const copilotCatalogFixture = `{"data":[
{"id":"gemini-4-neon","name":"Gemini 4 Neon","vendor":"Google","model_picker_enabled":true,
 "supported_endpoints":["/chat/completions"],
 "billing":{"token_prices":{"batch_size":1000000,"default":{"cache_read_price":15,"input_price":300,"output_price":1500}}},
 "capabilities":{"type":"chat","limits":{"max_context_window_tokens":1048576,"max_output_tokens":65536,"max_prompt_tokens":983040},
  "supports":{"reasoning_effort":["low","medium","high","xhigh"]}}},
{"id":"grok-4.7","name":"Grok 4.7","vendor":"xAI","model_picker_enabled":true,"supported_endpoints":["/responses"],
 "capabilities":{"type":"chat","limits":{"max_prompt_tokens":372000,"max_output_tokens":128000},"supports":{"reasoning_effort":["low","high"]}}},
{"id":"claude-haiku-4.5","name":"Claude Haiku 4.5","model_picker_enabled":true,"supported_endpoints":["/chat/completions","/v1/messages"],
 "capabilities":{"type":"chat","limits":{"max_prompt_tokens":136000},"supports":{}}},
{"id":"gpt-4o","name":"GPT-4o","model_picker_enabled":false,"capabilities":{"type":"chat"}},
{"id":"disabled","name":"Disabled","model_picker_enabled":true,"policy":{"state":"disabled"},"capabilities":{"type":"chat"}},
{"id":"text-embedding-3-small","name":"Embedding","capabilities":{"type":"embeddings"}}
]}`

func nativeCopilotFixture(t *testing.T, transport roundTripFunc) *CopilotProvider {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	setCopilotCatalogTransport(t, transport)
	p := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "oauth"}, "gemini-4-neon")
	p.apiBaseURL, p.sessionToken, p.sessionTokenExpiry = copilotDefaultAPIURL, "session", time.Now().Add(time.Hour)
	return p
}

func TestCopilotCatalogKeepsEffortsLimitsPricesAndProtocols(t *testing.T) {
	p := nativeCopilotFixture(t, func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("X-Github-Api-Version"); got != "2026-08-01" {
			t.Errorf("models API version %q", got)
		}
		return copilotCatalogResponse(http.StatusOK, copilotCatalogFixture), nil
	})
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	if want := []string{"gemini-4-neon", "grok-4.7", "claude-haiku-4.5"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("listed %v, want %v (non-picker, disabled and non-chat models hidden)", ids, want)
	}
	neon := models[0]
	if neon.InputLimit != 983040 || neon.OutputLimit != 65536 || neon.InputPrice != 3 || neon.OutputPrice != 15 ||
		!reflect.DeepEqual(neon.ReasoningEfforts, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("gemini-4-neon = %+v", neon)
	}
	if models[1].InputPrice != -1 || len(models[2].ReasoningEfforts) != 0 {
		t.Fatalf("unknown prices or efforts invented: %+v %+v", models[1], models[2])
	}
	if efforts, found := CopilotCachedReasoningEfforts("gemini-4-neon-xhigh"); !found || len(efforts) != 4 {
		t.Fatalf("cached efforts %v %v", efforts, found)
	}
}

func TestCopilotRouteSplitsEffortAndFollowsAdvertisedEndpoints(t *testing.T) {
	p := nativeCopilotFixture(t, func(*http.Request) (*http.Response, error) {
		return copilotCatalogResponse(http.StatusOK, copilotCatalogFixture), nil
	})
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model, reqEffort string
		want             copilotRoute
	}{
		{"gemini-4-neon-xhigh", "", copilotRoute{model: "gemini-4-neon", effort: "xhigh"}},
		{"gemini-4-neon-xhigh", "low", copilotRoute{model: "gemini-4-neon", effort: "low"}},
		{"grok-4.7-low", "", copilotRoute{model: "grok-4.7", effort: "low", responses: true}},
		// A model that advertises no efforts never receives one.
		{"claude-haiku-4.5", "high", copilotRoute{model: "claude-haiku-4.5"}},
		// Uncached models fall back to suffix and name rules.
		{"gpt-5.9-high", "", copilotRoute{model: "gpt-5.9", effort: "high", responses: true}},
	} {
		if got := p.route(Request{Model: tc.model, ReasoningEffort: tc.reqEffort}); got != tc.want {
			t.Errorf("route(%q, %q) = %+v, want %+v", tc.model, tc.reqEffort, got, tc.want)
		}
	}
}

func TestCopilotChatCompletionsSendsBareModelAndEffort(t *testing.T) {
	var sent map[string]any
	p := nativeCopilotFixture(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/models" {
			return copilotCatalogResponse(http.StatusOK, copilotCatalogFixture), nil
		}
		if req.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected %s", req.URL)
		}
		body, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Fatal(err)
		}
		stream := `data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n" +
			`data: {"choices":[{"index":0,"finish_reason":"stop","delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17,"reasoning_tokens":5}}` + "\n\ndata: [DONE]\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
	})
	p.creds.ExpiresAt = 0
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	stream, err := p.Stream(context.Background(), Request{Model: "gemini-4-neon-high", Messages: []Message{UserText("hi")}, MaxOutputTokens: 500000})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var usage *Usage
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if event.Type == EventUsage {
			usage = event.Use
		}
	}
	if sent["model"] != "gemini-4-neon" || sent["reasoning_effort"] != "high" || sent["max_tokens"] != float64(65536) {
		t.Fatalf("request model=%v effort=%v max_tokens=%v", sent["model"], sent["reasoning_effort"], sent["max_tokens"])
	}
	if usage == nil || usage.ReasoningTokens != 5 {
		t.Fatalf("top-level reasoning tokens lost: %+v", usage)
	}
}
