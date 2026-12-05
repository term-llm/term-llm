package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/providerhttp"
)

// specStreamBaseURL is the SpecStream API root; the search operation appends /web-search.
const specStreamBaseURL = "https://api.specstream.ai/v1"

// SpecStreamSearcher implements Searcher using the SpecStream Web Search API.
type SpecStreamSearcher struct {
	baseURL string
	client  *http.Client
	apiKey  string
}

func NewSpecStreamSearcher(apiKey string, client *http.Client) *SpecStreamSearcher {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &SpecStreamSearcher{
		baseURL: specStreamBaseURL,
		client:  client,
		apiKey:  strings.TrimSpace(apiKey),
	}
}

// specStreamResponse is the success envelope; results are inside "data".
type specStreamResponse struct {
	Data struct {
		Sources []specStreamSource `json:"sources"`
	} `json:"data"`
}

type specStreamSource struct {
	Title      string   `json:"title"`
	URL        string   `json:"url"`
	Snippet    string   `json:"snippet"`
	Highlights []string `json:"highlights"`
}

func (s *SpecStreamSearcher) Search(ctx context.Context, query string, maxResults int) ([]Result, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("empty query")
	}
	if maxResults <= 0 {
		maxResults = 10
	}
	if maxResults > 20 {
		maxResults = 20
	}

	// The fast tier returns ranked results with snippets; read_url fetches
	// full pages separately.
	params := url.Values{}
	params.Set("q", query)
	params.Set("num", strconv.Itoa(maxResults))
	params.Set("speed", "fast")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/web-search?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.apiKey)

	resp, err := doSearchRequest(s.client, req, s.apiKey != "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := readSearchResponse(resp)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, providerhttp.NewStatusErrorMessagef(resp, body, "specstream http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var specStreamResp specStreamResponse
	if err := json.Unmarshal(body, &specStreamResp); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	results := make([]Result, 0, len(specStreamResp.Data.Sources))
	for _, r := range specStreamResp.Data.Sources {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		snippet := strings.Join(r.Highlights, "\n")
		if strings.TrimSpace(snippet) == "" {
			snippet = r.Snippet
		}
		results = append(results, Result{
			Title:   r.Title,
			URL:     r.URL,
			Snippet: snippet,
		})
		if len(results) == maxResults {
			break
		}
	}
	return results, nil
}
