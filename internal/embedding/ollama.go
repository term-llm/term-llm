package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

const (
	ollamaDefaultModel = config.DefaultEmbedOllamaModel
	ollamaEmbedTimeout = 2 * time.Minute
)

// OllamaOptions holds the resolved settings for an Ollama embedding connection.
type OllamaOptions struct {
	Headers map[string]string // Extra headers; managed auth and protocol headers are ignored.
	APIKey  string            // Optional native Bearer credential.
}

// OllamaProvider implements EmbeddingProvider using Ollama's native API.
type OllamaProvider struct {
	baseURL string
	model   string
	client  *http.Client
	direct  *http.Client
}

func NewOllamaProvider(baseURL string, opts OllamaOptions) *OllamaProvider {
	baseURL = strings.TrimRight(baseURL, "/")
	// Config callers validate up front; direct callers get only the safe subset.
	headers, _ := providerhttp.NormalizeHeaders(opts.Headers)
	if opts.APIKey != "" {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["Authorization"] = "Bearer " + opts.APIKey
	}
	client := &http.Client{Timeout: ollamaEmbedTimeout}
	return &OllamaProvider{
		baseURL: baseURL,
		model:   ollamaDefaultModel,
		client:  client,
		direct:  providerhttp.WithHeaders(client, baseURL, false, headers),
	}
}

func (p *OllamaProvider) do(req *http.Request) (*http.Response, error) {
	if _, bound := proxyclient.Lookup(req.URL.String()); bound {
		return proxyclient.Do(p.client, req)
	}
	return p.direct.Do(req)
}

func (p *OllamaProvider) Name() string {
	return "Ollama"
}

func (p *OllamaProvider) DefaultModel() string {
	return ollamaDefaultModel
}

func (p *OllamaProvider) Embed(ctx context.Context, req EmbedRequest) (*EmbeddingResult, error) {
	model := p.model
	if req.Model != "" {
		model = req.Model
	}

	texts := prepareQwen3EmbeddingTexts(model, req.TaskType, req.Texts)

	// Ollama's /api/embed endpoint supports batch input.
	ollamaReq := ollamaEmbedRequest{
		Model: model,
		Input: texts,
	}

	jsonBody, err := json.Marshal(ollamaReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := p.baseURL + "/api/embed"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("Ollama request failed (is Ollama running at %s?): %w", p.baseURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, providerhttp.NewStatusError("Ollama", resp, body)
	}

	var ollamaResp ollamaEmbedResponse
	if err := json.Unmarshal(body, &ollamaResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	result := &EmbeddingResult{
		Model:      ollamaResp.Model,
		Embeddings: make([]Embedding, len(ollamaResp.Embeddings)),
	}

	for i, vec := range ollamaResp.Embeddings {
		result.Embeddings[i] = Embedding{
			Index:  i,
			Vector: vec,
		}
		if i < len(req.Texts) {
			result.Embeddings[i].Text = req.Texts[i]
		}
	}

	if len(result.Embeddings) > 0 {
		result.Dimensions = len(result.Embeddings[0].Vector)
	}

	return result, nil
}

func prepareQwen3EmbeddingTexts(model, taskType string, texts []string) []string {
	modelLower := strings.ToLower(model)
	if taskType != "RETRIEVAL_QUERY" || !strings.Contains(modelLower, "qwen3") || !strings.Contains(modelLower, "embedding") {
		return texts
	}
	prepared := make([]string, len(texts))
	for i, text := range texts {
		prepared[i] = "Instruct: Given a user question, retrieve relevant passages that answer it\nQuery: " + text
	}
	return prepared
}

// Ollama API types
type ollamaEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type ollamaEmbedResponse struct {
	Model      string      `json:"model"`
	Embeddings [][]float64 `json:"embeddings"`
}
