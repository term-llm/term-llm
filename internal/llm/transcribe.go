package llm

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/llm/providers/transcription"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func transcribeAndTruncate(ctx context.Context, filePath string, opts transcription.Options) (string, error) {
	opts.Client = defaultHTTPClient
	transcript, err := transcription.TranscribeFile(ctx, filePath, opts)
	if err != nil {
		return "", err
	}
	if opts.Provider == "elevenlabs" && opts.Timestamps {
		return transcript, nil
	}
	return TruncateTranscriptIfImplausible(ctx, filePath, transcript), nil
}

func transcribeChatGPTAndTruncate(ctx context.Context, filePath, language string, endpoint providerhttp.Endpoint) (string, error) {
	transcript, err := rp.TranscribeChatGPTWithEndpoint(ctx, filePath, language, endpoint)
	if err != nil {
		return "", err
	}
	return TruncateTranscriptIfImplausible(ctx, filePath, transcript), nil
}

// TranscribeWithConfig transcribes an audio file using the provider configured in cfg.
// providerOverride, if non-empty, overrides cfg.Transcription.Provider.
//
// Supported provider names: "openai" (default), "chatgpt" (ChatGPT OAuth), "mistral" (Voxtral), "venice", "elevenlabs", "local" (whisper.cpp server),
// "whisper-cli" (whisper.cpp CLI binary). The whisper-cli case is delegated back to cmd via
// the transcribeWhisperCLI function — callers that don't support it (e.g. Telegram) will get
// an unsupported-provider error, which is intentional.
func TranscribeWithConfig(ctx context.Context, cfg *config.Config, filePath, language, providerOverride string) (string, error) {
	providerName := providerOverride
	if providerName == "" {
		providerName = cfg.Transcription.Provider
	}
	if providerName == "" {
		providerName = "openai"
	}

	modelOverride := cfg.Transcription.Model
	getProviderConfig := func(name string) (*config.ProviderConfig, error) {
		providerCfg, err := cfg.GetResolvedProviderConfig(name)
		if err != nil {
			return nil, fmt.Errorf("provider %q: %w", name, err)
		}
		return providerCfg, nil
	}

	switch providerName {
	case "local":
		// whisper.cpp HTTP server — OpenAI-compatible endpoint, typically no auth required
		endpoint := "http://localhost:8080/inference"
		providerCfg, err := getProviderConfig("local_whisper")
		if err != nil {
			return "", err
		}
		if providerCfg != nil {
			baseURL, err := transcriptionProviderRoot("local_whisper", providerCfg)
			if err != nil {
				return "", err
			}
			if baseURL != "" {
				endpoint = baseURL + "/inference"
			}
		}
		headers, err := transcriptionProviderHeaders(providerCfg)
		if err != nil {
			return "", err
		}
		return transcribeAndTruncate(ctx, filePath, transcription.Options{
			Headers:  headers,
			Endpoint: endpoint,
			Model:    modelOverride,
			Language: language,
		})

	case "mistral":
		mistralCfg, err := getProviderConfig("mistral")
		if err != nil {
			return "", err
		}
		if mistralCfg == nil {
			mistralCfg = &config.ProviderConfig{}
		}
		apiKey, err := transcriptionProviderKey(mistralCfg)
		if err != nil {
			return "", err
		}
		if apiKey == "" {
			apiKey = os.Getenv("MISTRAL_API_KEY")
		}
		if apiKey == "" {
			return "", fmt.Errorf("transcription provider %q has no API key configured (providers.mistral.api_key or MISTRAL_API_KEY)", providerName)
		}
		endpoint := "https://api.mistral.ai/v1/audio/transcriptions"
		baseURL, err := transcriptionProviderRoot("mistral", mistralCfg)
		if err != nil {
			return "", err
		}
		if baseURL != "" {
			endpoint = strings.TrimRight(baseURL, "/") + "/audio/transcriptions"
		}
		model := modelOverride
		if model == "" {
			model = config.DefaultTranscriptionMistralModel
		}
		headers, err := transcriptionProviderHeaders(mistralCfg)
		if err != nil {
			return "", err
		}
		return transcribeAndTruncate(ctx, filePath, transcription.Options{
			Headers:  headers,
			APIKey:   apiKey,
			Endpoint: endpoint,
			Model:    model,
			Language: language,
		})

	case "venice":
		endpoint, provider, err := transcriptionFeatureEndpoint(cfg, "venice", cfg.Transcription.Venice.BaseURL, "https://api.venice.ai/api/v1", cfg.Transcription.Venice.Headers)
		if err != nil {
			return "", fmt.Errorf("venice transcription endpoint: %w", err)
		}
		apiKey, err := config.ResolveFirstCredential(
			cfg.Transcription.VeniceKey(),
			cfg.Audio.VeniceKey(),
			cfg.Image.VeniceKey(),
		)
		if err != nil {
			return "", fmt.Errorf("venice transcription credentials: %w", err)
		}
		if apiKey == "" {
			apiKey, err = transcriptionProviderKey(provider)
			if err != nil {
				return "", fmt.Errorf("venice transcription credentials: %w", err)
			}
		}
		if apiKey == "" {
			return "", fmt.Errorf("transcription provider %q has no API key configured (transcription.venice.api_key, VENICE_API_KEY, audio.venice.api_key, image.venice.api_key, or providers.venice.api_key)", providerName)
		}
		model := firstNonEmptyString(modelOverride, cfg.Transcription.Venice.Model, config.DefaultTranscriptionVeniceModel)
		return transcribeAndTruncate(ctx, filePath, transcription.Options{
			APIKey:     apiKey,
			Endpoint:   endpoint.BaseURL + "/audio/transcriptions",
			Headers:    endpoint.Headers,
			Model:      model,
			Language:   language,
			Provider:   "venice",
			Timestamps: cfg.Transcription.Timestamps,
		})

	case "elevenlabs":
		endpoint, provider, err := transcriptionFeatureEndpoint(cfg, "elevenlabs", cfg.Transcription.ElevenLabs.BaseURL, "https://api.elevenlabs.io/v1", cfg.Transcription.ElevenLabs.Headers)
		if err != nil {
			return "", fmt.Errorf("elevenlabs transcription endpoint: %w", err)
		}
		apiKey, err := config.ResolveFirstCredential(
			cfg.Transcription.ElevenLabsKey(),
			cfg.Audio.ElevenLabsKey(),
		)
		if err != nil {
			return "", fmt.Errorf("elevenlabs transcription credentials: %w", err)
		}
		if apiKey == "" {
			apiKey, err = transcriptionProviderKey(provider)
			if err != nil {
				return "", fmt.Errorf("elevenlabs transcription credentials: %w", err)
			}
		}
		if apiKey == "" {
			return "", fmt.Errorf("transcription provider %q has no API key configured (transcription.elevenlabs.api_key, ELEVENLABS_API_KEY, XI_API_KEY, audio.elevenlabs.api_key, or providers.elevenlabs.api_key)", providerName)
		}
		model := firstNonEmptyString(modelOverride, cfg.Transcription.ElevenLabs.Model, config.DefaultTranscriptionElevenLabsModel)
		return transcribeAndTruncate(ctx, filePath, transcription.Options{
			APIKey:     apiKey,
			Endpoint:   endpoint.BaseURL + "/speech-to-text",
			Headers:    endpoint.Headers,
			Model:      model,
			Language:   language,
			Provider:   "elevenlabs",
			Timestamps: cfg.Transcription.Timestamps,
		})

	case "chatgpt":
		// ChatGPT OAuth session; the backend chooses the model, so
		// transcription.model and timestamps are not applicable.
		endpoint, err := chatGPTTranscriptionEndpoint(cfg)
		if err != nil {
			return "", fmt.Errorf("chatgpt transcription endpoint: %w", err)
		}
		return transcribeChatGPTAndTruncate(ctx, filePath, language, endpoint)

	case "openai":
		endpoint, apiKey, err := openAITranscriptionTarget(cfg)
		if err != nil {
			return "", err
		}
		if apiKey == "" {
			return "", fmt.Errorf("transcription is not configured — set transcription.openai.api_key or providers.openai.api_key, or configure another transcription provider")
		}
		return transcribeAndTruncate(ctx, filePath, transcription.Options{
			APIKey:   apiKey,
			Endpoint: endpoint.URL("audio/transcriptions"),
			Headers:  endpoint.HeaderMap(),
			Model:    modelOverride,
			Language: language,
		})

	default:
		// Try looking up by name in providers map (allows any openai_compatible provider)
		providerCfg, err := getProviderConfig(providerName)
		if err != nil {
			return "", err
		}
		if providerCfg != nil {
			apiKey, err := transcriptionProviderKey(providerCfg)
			if err != nil {
				return "", err
			}
			if apiKey == "" {
				return "", fmt.Errorf("transcription provider %q has no API key configured", providerName)
			}
			base, err := transcriptionProviderRoot(providerName, providerCfg)
			if err != nil {
				return "", err
			}
			if base == "" {
				return "", fmt.Errorf("transcription provider %q requires a non-empty url or base_url", providerName)
			}
			headers, err := transcriptionProviderHeaders(providerCfg)
			if err != nil {
				return "", err
			}
			endpoint := base + "/audio/transcriptions"
			return transcribeAndTruncate(ctx, filePath, transcription.Options{
				APIKey:   apiKey,
				Endpoint: endpoint,
				Headers:  headers,
				Model:    modelOverride,
				Language: language,
			})
		}
		return "", fmt.Errorf("transcription provider %q not found in providers config (supported builtins: openai, chatgpt, mistral, venice, elevenlabs, local, whisper-cli)", providerName)
	}
}

func chatGPTTranscriptionEndpoint(cfg *config.Config) (providerhttp.Endpoint, error) {
	feature := cfg.Transcription.ChatGPT
	root := feature.BaseURL
	if strings.TrimSpace(root) == "" {
		root = "https://chatgpt.com/backend-api"
	}
	return cfg.ResolveFeatureEndpoint("chatgpt", "transcription.chatgpt.base_url", root, config.DefaultLiveChatGPTCallBaseURL, feature.Headers)
}

// openAITranscriptionTarget picks the endpoint and API key for
// transcription.provider: openai. A native providers.openai entry contributes
// its key, base_url and headers, with OPENAI_* environment fallbacks. An entry
// named openai of another type keeps its legacy routing: its own key goes only
// to its own endpoint, and no OpenAI organization/project headers are added.
func openAITranscriptionTarget(cfg *config.Config) (openaiapi.Endpoint, string, error) {
	const name = "openai"
	const path = "transcription.openai.base_url"
	feature := cfg.Transcription.OpenAI
	shared := cfg.GetProviderConfig(name)
	entry := shared
	legacy := shared != nil && config.InferProviderType(name, shared.Type) != config.ProviderTypeOpenAI
	fallback := openaiapi.Resolve(openaiapi.Endpoint{}).BaseURL
	selected := cfg
	if entry != nil {
		root := firstNonEmptyString(entry.ResolvedURL, entry.URL)
		if root != "" || legacy {
			bound := *entry
			bound.Type = config.ProviderTypeOpenAI
			bound.BaseURL = firstNonEmptyString(root, entry.BaseURL)
			selected = &config.Config{Providers: map[string]config.ProviderConfig{name: bound}}
			entry = &bound
		}
	}

	// A credentialless legacy entry does not select its foreign endpoint.
	// Decide this before resolving its root or extras, and retain only the
	// feature-local headers on the historical public endpoint fallback.
	var key string
	if legacy {
		fallback = ""
		if strings.TrimSpace(feature.BaseURL) == "" && entry.ProxyBinding == "" {
			if _, delegated := proxyclient.Lookup(entry.BaseURL); !delegated {
				var err error
				key, err = openAITranscriptionKey(feature.APIKey, shared)
				if err != nil {
					return openaiapi.Endpoint{}, "", err
				}
				if key == "" {
					public, err := (&config.Config{}).ResolveFeatureEndpoint(name, path, "", openaiapi.DefaultBaseURL, feature.Headers)
					return openaiapi.Endpoint{BaseURL: public.BaseURL, Headers: public.Headers}, os.Getenv("OPENAI_API_KEY"), err
				}
			}
		}
	}

	resolved, err := selected.ResolveFeatureEndpoint(name, path, feature.BaseURL, fallback, feature.Headers)
	if err != nil {
		return openaiapi.Endpoint{}, "", err
	}
	endpoint := openaiapi.Endpoint{BaseURL: resolved.BaseURL, Headers: resolved.Headers}
	if binding, delegated := proxyclient.Lookup(endpoint.BaseURL); delegated {
		return endpoint, binding.Token, nil
	}
	matched := entry != nil && featureMatchesTranscriptionProvider(entry, feature.BaseURL, resolved.BaseURL, fallback)
	if !matched {
		shared = nil
	} else if entry.ProxyBinding != "" {
		// Respect a gated provider binding even when proxy lookup did not
		// return a usable data-plane endpoint.
		if _, err := cfg.GetResolvedProviderConfig(name); err != nil {
			return openaiapi.Endpoint{}, "", err
		}
	}
	if key == "" {
		key, err = openAITranscriptionKey(feature.APIKey, shared)
		if err != nil {
			return openaiapi.Endpoint{}, "", err
		}
	}
	if legacy && matched {
		if resolved.BaseURL == "" {
			return openaiapi.Endpoint{}, "", fmt.Errorf("transcription provider %q requires a non-empty url or base_url", name)
		}
		return endpoint, key, nil
	}
	return config.OpenAIPlatformFeatureEndpoint(resolved, feature.Headers), firstNonEmptyString(key, os.Getenv("OPENAI_API_KEY")), nil
}

func openAITranscriptionKey(featureKey string, shared *config.ProviderConfig) (string, error) {
	key, err := config.Cred(featureKey).Resolve()
	if err != nil {
		return "", fmt.Errorf("transcription.openai.api_key: %w", err)
	}
	if key != "" {
		return key, nil
	}
	key, err = transcriptionProviderKey(shared)
	if err != nil || key != "" || shared == nil || config.Cred(shared.APIKey).IsDeferred() {
		return key, err
	}
	// Preserve the legacy named adapter's own environment fallback, but
	// don't use OPENAI_API_KEY as an implicit key for a compatible alias.
	kind := config.InferProviderType("openai", shared.Type)
	if spec, ok := config.BuiltinProviderOfType(kind); ok && spec.RequiresAPIKey() && kind != config.ProviderTypeOpenAI {
		return config.Cred("", spec.APIKeyEnv).Resolve()
	}
	return "", nil
}

// transcriptionProviderRoot treats the legacy url as an API root, just as
// base_url, and appends the transcription operation at the call site.
func transcriptionProviderRoot(name string, entry *config.ProviderConfig) (string, error) {
	if entry == nil {
		return "", nil
	}
	root, err := config.ResolveBaseURL("providers."+name+".url", firstNonEmptyString(entry.ResolvedURL, entry.URL), "")
	if err != nil || root != "" {
		return root, err
	}
	return config.ResolveBaseURL("providers."+name+".base_url", entry.BaseURL, "")
}

func transcriptionProviderKey(entry *config.ProviderConfig) (string, error) {
	if entry == nil {
		return "", nil
	}
	if entry.ResolvedAPIKey != "" {
		return entry.ResolvedAPIKey, nil
	}
	return config.Cred(entry.APIKey).Resolve()
}

func transcriptionProviderHeaders(entry *config.ProviderConfig) (map[string]string, error) {
	if entry == nil || entry.ProxyBinding != "" {
		return nil, nil
	}
	if entry.HeadersResolved() {
		return providerhttp.NormalizeHeaders(entry.Headers)
	}
	return config.ResolveHeaderValues(entry.Headers)
}

// Legacy transcription treats a named entry's url as an explicit trusted
// binding, even if the entry is not a native instance of the media provider.
// Present that root to the shared feature resolver rather than comparing a
// feature override against an unused base_url.
func transcriptionFeatureEndpoint(cfg *config.Config, name, override, fallback string, headers map[string]string) (providerhttp.Endpoint, *config.ProviderConfig, error) {
	path := "transcription." + name + ".base_url"
	entry := cfg.GetProviderConfig(name)
	selected := cfg
	if entry != nil {
		if legacy := firstNonEmptyString(entry.ResolvedURL, entry.URL); legacy != "" {
			bound := *entry
			bound.Type = config.ProviderType(name)
			bound.BaseURL = legacy
			selected = &config.Config{Providers: map[string]config.ProviderConfig{name: bound}}
			entry = &bound
		} else if entry.Type != "" && string(config.InferProviderType(name, entry.Type)) != name {
			entry = nil
		} else if string(config.InferProviderType(name, entry.Type)) != name {
			// Feature-only backends can have untyped legacy entries.
			bound := *entry
			bound.Type = config.ProviderType(name)
			selected = &config.Config{Providers: map[string]config.ProviderConfig{name: bound}}
		}
	}
	endpoint, err := selected.ResolveFeatureEndpoint(name, path, override, fallback, headers)
	if entry != nil && !featureMatchesTranscriptionProvider(entry, override, endpoint.BaseURL, fallback) {
		entry = nil
	}
	return endpoint, entry, err
}

// A different feature root cannot consume a named provider key (and must
// not resolve a deferred shared endpoint just to test equality).
func featureMatchesTranscriptionProvider(entry *config.ProviderConfig, override, root, fallback string) bool {
	if strings.TrimSpace(override) == "" || override == entry.BaseURL {
		return true
	}
	if config.Cred(entry.BaseURL).IsDeferred() {
		return false
	}
	shared, err := config.ResolveBaseURL("provider.base_url", entry.BaseURL, fallback)
	return err == nil && providerhttp.SameRoot(root, shared)
}
