package image

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/mediautil"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

const (
	chatGPTImageGenerateEndpoint = "https://chatgpt.com/backend-api/codex/images/generations"
	chatGPTImageEditEndpoint     = "https://chatgpt.com/backend-api/codex/images/edits"
	chatGPTImageQualityAuto      = "auto"
	chatGPTImageBackgroundAuto   = "auto"
)

var (
	chatGPTImageDefaultModel = config.DefaultImageChatGPTModel
	chatGPTImageHTTPClient   = &http.Client{}
)

// ChatGPTProvider implements ImageProvider using the Codex Images API,
// authenticated via the user's existing ChatGPT OAuth login.
type ChatGPTProvider struct {
	creds            *credentials.ChatGPTCredentials
	client           *http.Client
	model            string
	generateEndpoint string
	editEndpoint     string
}

// NewChatGPTProvider builds a ChatGPT image provider. The user must already be
// logged in with ChatGPT OAuth; image generation never starts an interactive
// authentication flow.
func NewChatGPTProvider(model string) (*ChatGPTProvider, error) {
	return NewChatGPTProviderWithBaseURL(model, strings.TrimSuffix(chatGPTImageGenerateEndpoint, "/images/generations"))
}

// NewChatGPTProviderWithBaseURL resolves delegated authentication before local login.
func NewChatGPTProviderWithBaseURL(model, baseURL string) (*ChatGPTProvider, error) {
	return newChatGPTProviderWithEndpoint(model, providerhttp.Endpoint{BaseURL: baseURL})
}

func newChatGPTProviderWithEndpoint(model string, endpoint providerhttp.Endpoint) (*ChatGPTProvider, error) {
	baseURL := endpoint.BaseURL
	model = normalizeChatGPTImageModel(model)

	creds, err := credentials.GetChatGPTCredentialsForEndpoint(baseURL)
	if err != nil {
		return nil, fmt.Errorf("chatgpt image provider requires ChatGPT login — run 'term-llm auth login chatgpt' first: %w", err)
	}
	if creds.IsExpired() {
		if err := credentials.RefreshChatGPTCredentials(creds); err != nil {
			return nil, fmt.Errorf("ChatGPT token refresh failed — run 'term-llm auth login chatgpt' to re-authenticate: %w", err)
		}
	}

	// The account identity is managed by OAuth, even when no ID is available.
	endpoint.Headers = maps.Clone(endpoint.Headers)
	delete(endpoint.Headers, http.CanonicalHeaderKey("ChatGPT-Account-ID"))
	if creds.Delegated() {
		endpoint.Headers = nil
	}
	return &ChatGPTProvider{
		creds:            creds,
		client:           endpoint.Client(chatGPTImageHTTPClient),
		model:            model,
		generateEndpoint: strings.TrimRight(baseURL, "/") + "/images/generations",
		editEndpoint:     strings.TrimRight(baseURL, "/") + "/images/edits",
	}, nil
}

func (p *ChatGPTProvider) Name() string             { return "ChatGPT (" + p.model + ")" }
func (p *ChatGPTProvider) SupportsEdit() bool       { return true }
func (p *ChatGPTProvider) SupportsMultiImage() bool { return false }

func (p *ChatGPTProvider) Generate(ctx context.Context, req GenerateRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	payload := chatGPTImageGenerationRequest{
		Model:      p.model,
		Prompt:     req.Prompt,
		Background: imageOption(req.Background, chatGPTImageBackgroundAuto),
		Quality:    imageOption(req.Quality, chatGPTImageQualityAuto),
		Size:       chatGPTImageSize(req.Size, req.AspectRatio),
	}
	debug := req.Debug || req.DebugRaw
	debugRawImageLog(debug, "ChatGPT Image Request", "POST %s\nmodel=%s prompt=%q quality=%s size=%s",
		p.generateEndpoint, payload.Model, payload.Prompt, payload.Quality, payload.Size)
	return p.doRequest(ctx, p.generateEndpoint, payload, debug)
}

func (p *ChatGPTProvider) Edit(ctx context.Context, req EditRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	if len(req.InputImages) == 0 {
		return nil, fmt.Errorf("no input image provided")
	}
	if len(req.InputImages) > 1 {
		return nil, fmt.Errorf("ChatGPT image provider only supports single image editing, got %d", len(req.InputImages))
	}

	input := req.InputImages[0]
	payload := chatGPTImageEditRequest{
		Images: []chatGPTImageURL{{
			ImageURL: "data:" + getMimeType(input.Path) + ";base64," + base64.StdEncoding.EncodeToString(input.Data),
		}},
		Model:      p.model,
		Prompt:     req.Prompt,
		Background: imageOption(req.Background, chatGPTImageBackgroundAuto),
		Quality:    imageOption(req.Quality, chatGPTImageQualityAuto),
		Size:       chatGPTImageSize(req.Size, req.AspectRatio),
	}
	debug := req.Debug || req.DebugRaw
	debugRawImageLog(debug, "ChatGPT Image Request", "POST %s\nmodel=%s prompt=%q quality=%s size=%s images=1 image_bytes=%d",
		p.editEndpoint, payload.Model, payload.Prompt, payload.Quality, payload.Size, len(input.Data))
	return p.doRequest(ctx, p.editEndpoint, payload, debug)
}

func (p *ChatGPTProvider) doRequest(ctx context.Context, endpoint string, payload any, debug bool) (*ImageResult, error) {
	headers := make(http.Header)
	if p.creds.AccountID != "" {
		headers.Set("ChatGPT-Account-ID", p.creds.AccountID)
	}
	headers.Set("originator", "term-llm")
	headers.Set("User-Agent", buildinfo.UserAgent())
	headers.Set("Accept", "application/json")

	body, _, err := providerhttp.DoJSONRequest(ctx, providerhttp.JSONRequestOptions{
		Client:         p.client,
		Method:         http.MethodPost,
		URL:            endpoint,
		APIKey:         p.creds.AccessToken,
		Payload:        payload,
		Provider:       "ChatGPT image",
		Headers:        headers,
		ExpectedStatus: http.StatusOK,
		Debug:          debug,
		RedactPayload:  true,
		ResponseLabel:  "ChatGPT Image Response",
		Debugf: func(label, format string, args ...any) {
			if label != "" { // The caller already logs request diagnostics.
				debugRawImageLog(true, label, format, args...)
			}
		},
	})
	if err != nil {
		return nil, err
	}

	var response chatGPTImageResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("failed to parse ChatGPT image response: %w", err)
	}
	if len(response.Data) == 0 || response.Data[0].B64JSON == "" {
		return nil, fmt.Errorf("no image data in ChatGPT image response")
	}
	imageData, err := base64.StdEncoding.DecodeString(response.Data[0].B64JSON)
	if err != nil {
		return nil, fmt.Errorf("failed to decode ChatGPT image: %w", err)
	}
	return &ImageResult{Data: imageData, MimeType: "image/png"}, nil
}

func normalizeChatGPTImageModel(model string) string {
	model = strings.TrimSpace(model)
	switch model {
	case "", "gpt-5.4-mini", "gpt-5.4":
		// These language models selected the old Responses API hop. Preserve old
		// configs while moving them to the dedicated Images API default.
		return chatGPTImageDefaultModel
	default:
		return model
	}
}

func chatGPTImageSize(size, aspectRatio string) string {
	if strings.TrimSpace(size) == "" && strings.TrimSpace(aspectRatio) == "" {
		return "auto"
	}
	return openaiSizeFromRequest("gpt-image-2", size, aspectRatio)
}

type chatGPTImageGenerationRequest struct {
	Model      string `json:"model"`
	Prompt     string `json:"prompt"`
	Background string `json:"background"`
	Quality    string `json:"quality"`
	Size       string `json:"size"`
}

type chatGPTImageEditRequest struct {
	Images     []chatGPTImageURL `json:"images"`
	Model      string            `json:"model"`
	Prompt     string            `json:"prompt"`
	Background string            `json:"background"`
	Quality    string            `json:"quality"`
	Size       string            `json:"size"`
}

type chatGPTImageURL struct {
	ImageURL string `json:"image_url"`
}

type chatGPTImageResponse struct {
	Data []struct {
		B64JSON string `json:"b64_json"`
	} `json:"data"`
}
