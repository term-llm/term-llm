package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/providerhttp"
)

// ContextSearcher implements Searcher using Context.dev Search and Highlights.
type ContextSearcher struct {
	baseURL string
	client  *http.Client
	apiKey  string
}

func NewContextSearcher(apiKey string, client *http.Client) *ContextSearcher {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &ContextSearcher{baseURL: "https://api.context.dev/v1", client: client, apiKey: apiKey}
}

type contextSearchResponse struct {
	Results []*contextSearchResult `json:"results"`
	Partial bool                   `json:"partial"`
}

type contextSearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Highlights  *struct {
		Code     string    `json:"code"`
		Passages []*string `json:"highlights"`
	} `json:"highlights"`
}

func (s *ContextSearcher) Search(ctx context.Context, query string, maxResults int) ([]Result, error) {
	if !utf8.ValidString(query) || strings.TrimSpace(query) == "" || utf8.RuneCountInString(query) > 500 {
		return nil, fmt.Errorf("context query must contain 1 to 500 characters")
	}
	if maxResults <= 0 {
		maxResults = 10
	}
	if maxResults > 20 {
		maxResults = 20
	}
	body, _ := json.Marshal(struct {
		Query             string          `json:"query"`
		NumResults        int             `json:"numResults"`
		HighlightsOptions map[string]bool `json:"highlightsOptions"`
	}{query, maxResults, map[string]bool{"enabled": true}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/web/search", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("context request could not be created")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	resp, err := doSearchRequest(s.client, req, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("context request failed")
	}
	defer resp.Body.Close()
	data, err := readSearchResponse(resp)
	if err != nil {
		return nil, fmt.Errorf("context response could not be read or exceeded its size limit")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerhttp.NewStatusErrorMessagef(resp, nil, "context HTTP %d", resp.StatusCode)
	}
	var reply contextSearchResponse
	if json.Unmarshal(data, &reply) != nil || reply.Results == nil || reply.Partial {
		return nil, fmt.Errorf("context returned invalid or partial search results")
	}
	results := make([]Result, 0, min(len(reply.Results), maxResults))
	for _, row := range reply.Results {
		if row == nil {
			return nil, fmt.Errorf("context returned an invalid search result")
		}
		parsed, err := url.Parse(row.URL)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
			continue
		}
		snippet := row.Description
		if row.Highlights != nil && row.Highlights.Code == "SUCCESS" {
			if row.Highlights.Passages == nil {
				return nil, fmt.Errorf("context returned invalid Highlights")
			}
			passages := make([]string, 0, len(row.Highlights.Passages))
			for _, p := range row.Highlights.Passages {
				if p == nil {
					return nil, fmt.Errorf("context returned invalid Highlights")
				}
				if strings.TrimSpace(*p) != "" {
					passages = append(passages, *p)
				}
			}
			if len(passages) > 0 {
				snippet = strings.Join(passages, "\n")
			}
		}
		results = append(results, Result{Title: row.Title, URL: row.URL, Snippet: snippet})
		if len(results) == maxResults {
			break
		}
	}
	return results, nil
}
