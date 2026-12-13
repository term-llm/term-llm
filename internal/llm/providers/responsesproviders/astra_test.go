package responsesproviders

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestAstraCapabilitiesAreNotWireEfforts(t *testing.T) {
	var raw chatGPTModelInfo
	err := json.Unmarshal([]byte(`{
      "slug":"gpt-6.3-astra", "input_modalities":["text","image","audio"],
      "context_window":272000, "max_context_window":872000,
      "supported_reasoning_levels":["low", "medium", "high", "xhigh", "max", "ultra", {"effort":"persistent"}],
      "default_reasoning_level":"medium", "additional_speed_tiers":["fast"],
      "model_messages":{"persistent_turn_budget":{"budget_seconds":86400,"refresh_interval_seconds":43200,"instructions":"not a setting"}}
    }`), &raw)
	if err != nil {
		t.Fatal(err)
	}
	m := raw.toModelInfo()
	if m.InputLimit != 272000 || m.MaxContext != 872000 || m.DefaultReasoningEffort != "medium" || !slices.Equal(m.ReasoningEfforts, []string{"low", "medium", "high", "xhigh", "max"}) || !slices.Equal(m.ReasoningModes, []string{"persistent"}) || m.PersistentBudgetSeconds != 86400 || m.PersistentRefreshSeconds != 43200 || !slices.Contains(m.InputModalities, "audio") {
		t.Fatalf("%+v", m)
	}
	copy := cloneChatGPTCatalog([]ModelInfo{m})[0]
	copy.InputModalities[2], copy.ReasoningModes[0] = "video", "other"
	if m.InputModalities[2] != "audio" || m.ReasoningModes[0] != "persistent" {
		t.Fatal("catalog cache aliased")
	}
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), "not a setting") {
		t.Fatal("catalog prompt leaked into cache")
	}
	raw.ModelMessages.PersistentTurnBudget.Seconds = 0
	if len(raw.toModelInfo().ReasoningModes) != 0 {
		t.Fatal("missing deadline must not enable persistent")
	}
}

func TestAstraGrantSurvivesRefreshFailureOnlyWithinRootTurn(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	orig := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = orig }()
	calls := 0
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("offline") })}
	p := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{AccessToken: "test-token", AccountID: "test-account", ExpiresAt: time.Now().Add(time.Hour).Unix()}, Astra63)
	info := OpenAIAstra63()
	cache := chatGPTModelsCache{AccountID: p.creds.AccountID, ClientVersion: chatGPTModelsClientVersion, FetchedAt: time.Now(), Models: []ModelInfo{info}}
	if err := saveChatGPTModelsCache(cache); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	media := Request{Messages: []Message{{Role: core.RoleUser, Parts: []Part{{Type: core.PartFile, FileData: &core.ToolFileData{MediaType: "audio/wav"}}}}}}
	persistent := media
	persistent.Persistent = core.NewPersistentTurn()
	if audio, err := p.astraInputs(ctx, persistent, Astra63); err != nil || !audio || calls != 0 {
		t.Fatalf("fresh grant: %v %v, calls %d", audio, err, calls)
	}
	cache.FetchedAt = time.Now().Add(-time.Hour)
	if err := saveChatGPTModelsCache(cache); err != nil {
		t.Fatal(err)
	}
	if audio, err := p.astraInputs(ctx, persistent, Astra63); err != nil || !audio || calls != 0 {
		t.Fatalf("rechecked active grant: %v %v calls %d", audio, err, calls)
	}
	if _, err := p.astraInputs(ctx, persistent, "gpt-6.2-astra"); err == nil {
		t.Fatal("grant followed a model change")
	}
	persistent.Persistent = core.NewPersistentTurn()
	if _, err := p.astraInputs(ctx, persistent, Astra63); err == nil || calls != 1 {
		t.Fatal("stale facts granted a new Persistent turn")
	}
	if audio, err := p.astraInputs(ctx, media, Astra63); err != nil || !audio {
		t.Fatalf("lost previously advertised audio: %v %v", audio, err)
	}
	cache.Models[0].InputModalities = nil
	if err := saveChatGPTModelsCache(cache); err != nil {
		t.Fatal(err)
	}
	if _, err := p.astraInputs(ctx, media, Astra63); err == nil || !strings.Contains(err.Error(), "verify audio") {
		t.Fatalf("unknown audio support: %v", err)
	}
	cache.FetchedAt = time.Now()
	cache.Models[0].ReasoningEfforts = []string{"low", "persistent"}
	cache.Models[0].ReasoningModes = nil
	cache.normalize()
	if cache.fresh() || !slices.Equal(cache.Models[0].ReasoningEfforts, []string{"low"}) {
		t.Fatal("stale effort was admitted")
	}
}

func TestAstraChatGPTKeepsSilentFramesWithTheirLabels(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	p := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{AccessToken: "test-token", AccountID: "synthetic", ExpiresAt: time.Now().Add(time.Hour).Unix()}, Astra63)
	if err := saveChatGPTModelsCache(chatGPTModelsCache{AccountID: p.creds.AccountID, ClientVersion: chatGPTModelsClientVersion, FetchedAt: time.Now(), Models: []ModelInfo{OpenAIAstra63()}}); err != nil {
		t.Fatal(err)
	}
	var bodies []map[string]json.RawMessage
	p.responsesClient = recordedPersistentClient(t, &bodies)
	result := &core.ToolResult{ID: "c", Name: "inspect_media", ContentParts: []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "Frame at 50 ms"},
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/jpeg", Base64: "AQID"}},
	}}
	stream, err := p.Stream(t.Context(), Request{Messages: []Message{UserText("look"), {Role: core.RoleAssistant, Parts: []Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "c", Name: "inspect_media", Arguments: json.RawMessage(`{}`)}}}}, {Role: core.RoleTool, Parts: []Part{{Type: core.PartToolResult, ToolResult: result}}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStreamToDone(t, stream)
	input := string(bodies[0]["input"])
	if !strings.Contains(input, `"output":[{"type":"input_text","text":"Frame at 50 ms"},{"type":"input_image"`) || strings.Contains(input, `"input_audio"`) {
		t.Fatalf("unexpected silent output: %s", input)
	}
}
