package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
)

// Both Web pickers must agree on effort support for named Gemini providers.
func TestGeminiWebPickerEfforts(t *testing.T) {
	t.Setenv("TERM_LLM_AT_MENTIONS", "1")
	s := geminiHandlerServer(t, "work", config.ProviderConfig{Type: config.ProviderTypeGemini, Models: []string{"gemini-4-neon", "future-high"}})
	s.cfgRef.ProviderDiscovery = config.ProviderDiscoveryConfig
	bootstrap.RegisterModelLimits(s.cfgRef)
	t.Cleanup(func() { bootstrap.RegisterModelLimits(&config.Config{}) })
	rr := httptest.NewRecorder()
	s.handleModels(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list struct {
		Data []struct {
			ID      string   `json:"id"`
			Efforts []string `json:"reasoning_efforts"`
		} `json:"data"`
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/models: %d: %s", rr.Code, rr.Body)
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	efforts := map[string][]string{}
	for _, row := range list.Data {
		efforts[row.ID] = row.Efforts
	}
	if unknown, ok := efforts["future-high"]; !ok || len(unknown) != 0 || !slices.Equal(efforts["gemini-4-neon"], []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("unexpected picker efforts: %v", efforts)
	}
	got := mentionResponse(t, postMentionSearch(t, s.httpHandler(), mentionTestRequest("@model:work:gemini-4-neon#xhi"), ""))
	if got.ModelsPending || len(got.ModelItems) != 1 || got.ModelItems[0].InsertText != "work:gemini-4-neon-xhigh" {
		t.Fatalf("unexpected effort completion: %+v", got)
	}
}
