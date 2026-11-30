package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

type modelListPage struct {
	Models []struct {
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		InputTokenLimit            int      `json:"inputTokenLimit"`
		OutputTokenLimit           int      `json:"outputTokenLimit"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	} `json:"models"`
	NextPageToken string `json:"nextPageToken"`
}

// ListModels returns models advertising generateContent from the configured Gemini endpoint.
func (p *Provider) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	var models []core.ModelInfo
	seenIDs := make(map[string]bool)
	seenTokens := make(map[string]bool)
	for token := ""; ; {
		page, err := p.listModelPage(ctx, token)
		if err != nil {
			return nil, err
		}
		for _, m := range page.Models {
			id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
			if id == "" || seenIDs[id] || !slices.Contains(m.SupportedGenerationMethods, "generateContent") {
				continue
			}
			seenIDs[id] = true
			models = append(models, core.ModelInfo{
				ID: id, DisplayName: m.DisplayName,
				InputLimit: m.InputTokenLimit, OutputLimit: m.OutputTokenLimit,
				InputPrice: -1, OutputPrice: -1, ReasoningEfforts: ReasoningEfforts(id),
			})
		}
		token = page.NextPageToken
		if token == "" {
			return models, nil
		}
		if seenTokens[token] {
			return nil, fmt.Errorf("list Gemini models: repeated page token")
		}
		seenTokens[token] = true
	}
}

func (p *Provider) listModelPage(ctx context.Context, token string) (modelListPage, error) {
	var page modelListPage
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL, nil)
	if err != nil {
		return page, fmt.Errorf("create Gemini model list request: %w", err)
	}
	if token != "" {
		q := req.URL.Query()
		q.Set("pageToken", token)
		req.URL.RawQuery = q.Encode()
	}
	req.Header.Set("Accept", "application/json")
	if p.apiKey != "" {
		req.Header.Set("x-goog-api-key", p.apiKey)
	}
	if p.extraHeaders != nil {
		setNonEmptyHeaders(req.Header, p.extraHeaders(ctx))
	}
	// Go forwards custom auth headers across origins. Catalog pages are fetched
	// from the configured endpoint only, never from a redirect target.
	client := *p.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := proxyclient.Do(&client, req)
	if err != nil {
		return page, fmt.Errorf("list Gemini models: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return page, providerhttp.NewStatusError("Gemini", resp, providerhttp.ReadBodyAndClose(resp, 64<<10))
	}
	defer resp.Body.Close()
	body, err := providerhttp.ReadBounded(resp.Body, 8<<20)
	if err != nil {
		return page, fmt.Errorf("read Gemini model list: %w", err)
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return page, fmt.Errorf("decode Gemini model list: %w", err)
	}
	return page, nil
}
