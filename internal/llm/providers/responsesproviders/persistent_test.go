package responsesproviders

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/openaiapi"
)

func recordedPersistentClient(t *testing.T, bodies *[]map[string]json.RawMessage) *ResponsesClient {
	t.Helper()
	return &ResponsesClient{
		BaseURL: "https://responses.test/v1/responses",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var got map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode request: %v", err)
				return nil, err
			}
			*bodies = append(*bodies, got)
			sse := `data: {"type":"response.completed","response":{"id":"resp_test"}}` + "\n\n"
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})},
	}
}

func TestPersistentAdaptersHaveDistinctWireMappings(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	var chatBodies, apiBodies []map[string]json.RawMessage
	chat := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{AccessToken: "test-token", AccountID: "test-account", ExpiresAt: time.Now().Add(time.Hour).Unix()}, Astra63+"-high")
	if err := saveChatGPTModelsCache(chatGPTModelsCache{AccountID: chat.creds.AccountID, ClientVersion: chatGPTModelsClientVersion, FetchedAt: time.Now(), Models: []ModelInfo{OpenAIAstra63()}}); err != nil {
		t.Fatal(err)
	}
	chat.responsesClient = recordedPersistentClient(t, &chatBodies)
	api := &OpenAIProvider{model: Astra63, effort: "high", endpoint: openaiapi.Public(), responsesClient: recordedPersistentClient(t, &apiBodies)}
	for _, p := range []Provider{chat, api} {
		for _, persistent := range []*core.PersistentTurn{nil, core.NewPersistentTurn()} {
			req := Request{Persistent: persistent, Messages: []Message{UserText("do task")}, MaxOutputTokens: 256, SessionID: "test"}
			s, err := p.Stream(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			drainStreamToDone(t, s)
			_ = s.Close()
		}
	}
	for _, body := range []map[string]json.RawMessage{chatBodies[0], apiBodies[0]} {
		if !strings.Contains(string(body["reasoning"]), `"effort":"high"`) || len(body["tools"]) != 0 || strings.Contains(string(body["input"]), "hard deadline") {
			t.Fatalf("non-persistent dispatch changed: %s %s %s", body["reasoning"], body["tools"], body["input"])
		}
	}
	chatReq := chatBodies[1]
	if string(chatReq["reasoning"]) != `{"effort":"disabled","summary":"auto"}` || !strings.Contains(string(chatReq["tools"]), `"name":"persistent_clock"`) || !strings.Contains(string(chatReq["input"]), "local hard deadline is ") || string(chatReq["max_output_tokens"]) != "256" {
		t.Fatalf("ChatGPT persistent envelope did not use the local clock: reasoning=%s tools=%s input=%s tokens=%s", chatReq["reasoning"], chatReq["tools"], chatReq["input"], chatReq["max_output_tokens"])
	}
	apiReq := apiBodies[1]
	if string(apiReq["reasoning"]) != `{"experimental":{"persistent":{"deadline":"24h"}}}` || string(apiReq["tools"]) != `[{"type":"clock"}]` || string(apiReq["store"]) != "false" || len(apiReq["previous_response_id"]) != 0 || string(apiReq["include"]) != `["reasoning.encrypted_content"]` {
		t.Fatalf("public persistent envelope incorrect: %+v", apiReq)
	}
}

func TestPersistentAdaptersRejectBypassAndConflictingControls(t *testing.T) {
	api := &OpenAIProvider{model: Astra63, endpoint: openaiapi.Public()}
	chat := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{AccessToken: "test-token", ExpiresAt: time.Now().Add(time.Hour).Unix()}, Astra63)
	for _, p := range []Provider{chat, api} {
		for _, effort := range []string{"persistent", " DISABLED ", "Persistent"} {
			if _, err := p.Stream(context.Background(), Request{ReasoningEffort: effort}); err == nil || !strings.Contains(err.Error(), "explicit root-turn opt-in") {
				t.Errorf("%s accepted raw effort %q: %v", p.Name(), effort, err)
			}
		}
		for _, req := range []Request{
			{ReasoningEffort: "high"},
			{Ephemeral: true},
			{Responses: &core.ResponsesOptions{ReasoningMode: "pro"}},
			{Responses: &core.ResponsesOptions{MultiAgent: core.MultiAgentOptions{Enabled: true}}},
		} {
			req.Persistent = core.NewPersistentTurn()
			if _, err := p.Stream(context.Background(), req); err == nil || !strings.Contains(err.Error(), "persistent reasoning") {
				t.Errorf("%s accepted incompatible request: %+v error=%v", p.Name(), req, err)
			}
		}
	}
	if _, err := api.Stream(context.Background(), Request{Model: "gpt-5.6-sol", Persistent: core.NewPersistentTurn()}); err == nil {
		t.Fatal("accepted persistent on GPT-5.6")
	}
	api.responsesOptions = core.ResponsesOptions{MultiAgent: core.MultiAgentOptions{Enabled: true}}
	if _, err := api.Stream(context.Background(), Request{Persistent: core.NewPersistentTurn()}); err == nil || !strings.Contains(err.Error(), "multi-agent") {
		t.Fatalf("inherited multi-agent was not rejected: %v", err)
	}
}
