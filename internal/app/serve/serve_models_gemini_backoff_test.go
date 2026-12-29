package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGeminiWebRefreshRetainsRowsDuringScopedBackoff(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-goog-api-key")
		if calls.Add(1) > 1 && key == "first" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"models":[{"name":"models/%s","inputTokenLimit":12345,"supportedGenerationMethods":["generateContent"]}]}`, key)
	}))
	defer api.Close()
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: api.URL, APIKey: "first"}
	s := geminiHandlerServer(t, "work", pc)
	checkGeminiHandlerModels(t, s, "work", "first")
	_, key, err := llm.GeminiDiscoveryScope(pc)
	must.NoErr(t, err)
	rows, _ := s.modelsCache.Snapshot("\x00"+key, time.Now())
	s.modelsCache.Store("\x00"+key, rows, time.Time{}, 0)
	for i := 0; i < 2; i++ {
		rows, _, err := s.listModels(t.Context(), "work", true)
		if err != nil || len(rows) != 1 || rows[0].ID != "first" || rows[0].InputLimit != 12345 {
			t.Fatalf("refresh %d: stale rows = %+v, err = %v", i, rows, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("got %d requests, want initial success and one failed refresh", got)
	}
	// A refresh outside serve must see the same marker.
	_, _ = llm.ListGeminiModelsForRefresh(t.Context(), key, func(context.Context) ([]core.ModelInfo, error) {
		t.Error("Web failure did not back off the raw scope")
		return nil, nil
	})
	pc.APIKey = "second"
	s.cfgRef.Providers["work"] = pc
	checkGeminiHandlerModels(t, s, "work", "second")
}

func TestGeminiWebCanceledRequestDoesNotBackOff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			cancel()
			http.Error(w, "request canceled", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"models":[{"name":"models/recovered","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer api.Close()
	s := geminiHandlerServer(t, "gemini", config.ProviderConfig{BaseURL: api.URL, APIKey: "key"})
	_, _, _ = s.listModels(ctx, "gemini", true)
	checkGeminiHandlerModels(t, s, "gemini", "recovered")
	if got := calls.Load(); got != 2 {
		t.Errorf("upstream requests = %d, want 2", got)
	}
}
