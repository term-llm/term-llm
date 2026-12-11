package embedding

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// EmbeddingResult contains the embeddings and metadata from an API call
type EmbeddingResult struct {
	Model      string      `json:"model"`
	Dimensions int         `json:"dimensions"`
	Embeddings []Embedding `json:"embeddings"`
	Usage      *UsageInfo  `json:"usage,omitempty"`
}

// Embedding holds a single text's embedding vector
type Embedding struct {
	Text   string    `json:"text"`
	Index  int       `json:"index"`
	Vector []float64 `json:"vector"`
}

// UsageInfo contains token usage information
type UsageInfo struct {
	PromptTokens int64 `json:"prompt_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

// EmbedRequest contains parameters for generating embeddings
type EmbedRequest struct {
	Texts      []string // Input texts to embed
	Model      string   // Model override (empty = provider default)
	Dimensions int      // Custom dimensions (0 = model default)
	TaskType   string   // Gemini task type hint (empty = none)
}

// EmbeddingProvider is the interface for embedding providers
type EmbeddingProvider interface {
	// Name returns the provider name for display
	Name() string

	// DefaultModel returns the default embedding model for this provider
	DefaultModel() string

	// Embed generates embeddings for the given texts.
	Embed(ctx context.Context, req EmbedRequest) (*EmbeddingResult, error)
}

// NewEmbeddingProvider creates an embedding provider based on config
func NewEmbeddingProvider(cfg *config.Config, providerOverride string) (EmbeddingProvider, error) {
	providerStr := strings.TrimSpace(providerOverride)
	if providerStr == "" {
		providerStr = strings.TrimSpace(cfg.Embed.Provider)
	}
	if providerStr == "" {
		providerStr = inferEmbeddingProvider(cfg)
	}
	if providerStr == "" {
		return nil, fmt.Errorf("no embedding provider configured. Set embed.provider or configure GEMINI_API_KEY/OPENAI_API_KEY")
	}

	// Parse provider:model syntax
	provider, model := parseProviderModel(providerStr)

	switch provider {
	case "openai":
		apiKey, err := cfg.Embed.OpenAIKey().Resolve()
		if err != nil {
			return nil, fmt.Errorf("embed.openai.api_key: %w", err)
		}
		if apiKey == "" {
			return nil, fmt.Errorf("OPENAI_API_KEY not configured. Set environment variable or add to embed.openai.api_key in config")
		}
		endpoint, err := cfg.OpenAIEndpointForFeature("embed.openai.base_url", cfg.Embed.OpenAI.BaseURL, cfg.Embed.OpenAI.Headers)
		if err != nil {
			return nil, fmt.Errorf("OpenAI embedding endpoint: %w", err)
		}

		p := NewOpenAIProviderWithEndpoint(apiKey, endpoint)
		if model != "" {
			p.model = model
		}
		return p, nil

	case "chatgpt":
		root := cfg.Embed.ChatGPT.BaseURL
		if strings.TrimSpace(root) == "" {
			root = openaiapi.DefaultBaseURL
		}
		endpoint, err := cfg.ResolveFeatureEndpoint("chatgpt", "embed.chatgpt.base_url", root, config.DefaultLiveChatGPTCallBaseURL, cfg.Embed.ChatGPT.Headers)
		if err != nil {
			return nil, err
		}
		p := newChatGPTProviderWithEndpoint(openaiapi.Endpoint{BaseURL: endpoint.BaseURL, Headers: endpoint.Headers})
		if model != "" {
			p.model = model
		}
		return p, nil

	case "venice":
		return newConfiguredVeniceProvider(cfg, model)

	case "gemini":
		apiKey, err := cfg.Embed.GeminiKey().Resolve()
		if err != nil {
			return nil, fmt.Errorf("embed.gemini.api_key: %w", err)
		}
		if apiKey == "" {
			return nil, fmt.Errorf("GEMINI_API_KEY not configured. Set environment variable or add to embed.gemini.api_key in config")
		}
		p := NewGeminiProvider(apiKey)
		baseURL, err := cfg.ResolveFeatureEndpoint("gemini", "embed.gemini.base_url", cfg.Embed.Gemini.BaseURL, strings.TrimSuffix(geminiEmbedBaseURL, "/models"), cfg.Embed.Gemini.Headers)
		if err != nil {
			return nil, fmt.Errorf("embed.gemini.base_url: %w", err)
		}
		p.baseURL = baseURL.BaseURL + "/models"
		p.headers = baseURL.Headers
		if model != "" {
			p.model = model
		}
		return p, nil

	case "jina":
		apiKey, err := cfg.Embed.JinaKey().Resolve()
		if err != nil {
			return nil, fmt.Errorf("embed.jina.api_key: %w", err)
		}
		if apiKey == "" {
			return nil, fmt.Errorf("JINA_API_KEY not configured. Get a free key at https://jina.ai/embeddings/ and set JINA_API_KEY or add to embed.jina.api_key in config")
		}
		p := NewJinaProvider(apiKey)
		baseURL, err := cfg.ResolveFeatureEndpoint("jina", "embed.jina.base_url", cfg.Embed.Jina.BaseURL, strings.TrimSuffix(jinaEndpoint, "/embeddings"), cfg.Embed.Jina.Headers)
		if err != nil {
			return nil, fmt.Errorf("embed.jina.base_url: %w", err)
		}
		p.baseURL = baseURL.BaseURL
		p.headers = baseURL.Headers
		if model != "" {
			p.model = model
		}
		return p, nil

	case "voyage":
		apiKey, err := cfg.Embed.VoyageKey().Resolve()
		if err != nil {
			return nil, fmt.Errorf("embed.voyage.api_key: %w", err)
		}
		if apiKey == "" {
			return nil, fmt.Errorf("VOYAGE_API_KEY not configured. Set environment variable or add to embed.voyage.api_key in config")
		}
		p := NewVoyageProvider(apiKey)
		baseURL, err := cfg.ResolveFeatureEndpoint("voyage", "embed.voyage.base_url", cfg.Embed.Voyage.BaseURL, strings.TrimSuffix(voyageEndpoint, "/embeddings"), cfg.Embed.Voyage.Headers)
		if err != nil {
			return nil, fmt.Errorf("embed.voyage.base_url: %w", err)
		}
		p.baseURL = baseURL.BaseURL
		p.headers = baseURL.Headers
		if model != "" {
			p.model = model
		}
		return p, nil

	case "ollama":
		p, err := newConfiguredOllamaProvider(cfg)
		if err != nil {
			return nil, err
		}
		if model != "" {
			p.model = model
		}
		return p, nil

	default:
		return nil, fmt.Errorf("unknown embedding provider: %s (valid: gemini, openai, chatgpt, venice, jina, voyage, ollama)", provider)
	}
}

func newConfiguredVeniceProvider(cfg *config.Config, model string) (*VeniceProvider, error) {
	feature := cfg.Embed.Venice
	const name = "venice"
	pc := cfg.GetProviderConfig(name)
	if pc != nil && config.InferProviderType(name, pc.Type) != config.ProviderTypeVenice {
		pc = nil
	}
	if pc == nil && strings.TrimSpace(feature.BaseURL) == "" && strings.TrimSpace(feature.APIKey) == "" && len(feature.Headers) == 0 {
		return nil, fmt.Errorf("Venice embedding requires a native providers.venice entry or explicit embed.venice settings")
	}
	endpoint, err := cfg.ResolveFeatureEndpoint(name, "embed.venice.base_url", feature.BaseURL, veniceEmbedBaseURL, feature.Headers)
	if err != nil {
		return nil, err
	}
	apiKey, err := veniceEmbeddingKey(cfg, endpoint.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("resolve Venice embedding API key: %w", err)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("Venice embedding API key not configured: set embed.venice.api_key or configure credentials for the matching native endpoint")
	}
	p := NewVeniceProvider(apiKey, endpoint.BaseURL)
	p.headers = endpoint.Headers
	if model != "" {
		p.model = model
	}
	return p, nil
}

func veniceEmbeddingKey(cfg *config.Config, root string) (string, error) {
	if binding, delegated := proxyclient.Lookup(root); delegated {
		return binding.Token, nil
	}
	feature := cfg.Embed.Venice
	key, err := config.Cred(feature.APIKey).Resolve()
	if key != "" || err != nil {
		return key, err
	}
	shared := scopedEmbeddingProvider(cfg, "venice", feature.BaseURL, root, veniceEmbedBaseURL)
	if shared != nil || providerhttp.SameRoot(root, veniceEmbedBaseURL) {
		return embeddingProviderKey(shared, "VENICE_API_KEY")
	}
	return "", nil
}

func newConfiguredOllamaProvider(cfg *config.Config) (*OllamaProvider, error) {
	feature := cfg.Embed.Ollama
	fallback := config.DefaultEmbedOllamaBaseURL
	if pc := cfg.GetProviderConfig("ollama"); pc != nil && config.InferProviderType("ollama", pc.Type) == config.ProviderTypeOllama {
		if host := strings.TrimSpace(os.Getenv("OLLAMA_HOST")); host != "" {
			if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
				host = "http://" + host
			}
			fallback = host
		}
	}
	// The embedding endpoint defaults to local even when chat is remote.
	// Treat the local default as an independently selected root, and use the
	// inference fallback only when deciding whether that root can inherit.
	root := feature.BaseURL
	if strings.TrimSpace(root) == "" {
		root = config.DefaultEmbedOllamaBaseURL
	}
	endpoint, err := cfg.ResolveFeatureEndpoint("ollama", "embed.ollama.base_url", root, fallback, feature.Headers)
	if err != nil {
		return nil, err
	}
	var opts OllamaOptions
	if _, delegated := proxyclient.Lookup(endpoint.BaseURL); !delegated {
		opts.Headers = endpoint.Headers
		opts.APIKey, err = config.Cred(feature.APIKey).Resolve()
		if err == nil && opts.APIKey == "" {
			if shared := scopedEmbeddingProvider(cfg, "ollama", root, endpoint.BaseURL, fallback); shared != nil {
				opts.APIKey, err = embeddingProviderKey(shared)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("resolve Ollama embedding API key: %w", err)
		}
	}
	return NewOllamaProvider(endpoint.BaseURL, opts), nil
}

func scopedEmbeddingProvider(cfg *config.Config, name, override, root, fallback string) *config.ProviderConfig {
	shared := cfg.GetProviderConfig(name)
	if shared == nil || string(config.InferProviderType(name, shared.Type)) != name {
		return nil
	}
	if strings.TrimSpace(override) == "" || override == shared.BaseURL {
		return shared
	}
	if !config.Cred(shared.BaseURL).IsDeferred() {
		base, err := config.ResolveBaseURL("providers."+name+".base_url", shared.BaseURL, fallback)
		if err == nil && providerhttp.SameRoot(base, root) {
			return shared
		}
	}
	return nil
}

func embeddingProviderKey(pc *config.ProviderConfig, env ...string) (string, error) {
	if pc != nil {
		if pc.ResolvedAPIKey != "" {
			return pc.ResolvedAPIKey, nil
		}
		return config.Cred(pc.APIKey, env...).Resolve()
	}
	return config.Cred("", env...).Resolve()
}

// InferEmbeddingProvider returns an available embedding provider based on
// configured credentials. Preference order: gemini, then openai.
func InferEmbeddingProvider(cfg *config.Config) string {
	return inferEmbeddingProvider(cfg)
}

// inferEmbeddingProvider returns the best available provider based on configured
// embedding credentials. Returns empty string when no provider can be inferred.
func inferEmbeddingProvider(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	// Availability checks must not resolve deferred credentials: inferring a
	// provider should never unlock a vault.
	if cfg.Embed.GeminiKey().Configured() {
		return "gemini"
	}
	if cfg.Embed.OpenAIKey().Configured() {
		return "openai"
	}
	return ""
}

// parseProviderModel parses "provider:model" or just "provider" from a string.
func parseProviderModel(s string) (string, string) {
	parts := strings.SplitN(s, ":", 2)
	provider := strings.TrimSpace(parts[0])
	model := ""
	if len(parts) == 2 {
		model = strings.TrimSpace(parts[1])
	}
	return provider, model
}

// CosineSimilarity computes the cosine similarity between two vectors.
// Returns a value between -1 and 1, where 1 means identical direction.
func CosineSimilarity(a, b []float64) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}

	var dotProduct, normA, normB float64
	for i := range a {
		dotProduct += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}

	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return dotProduct / denom
}
