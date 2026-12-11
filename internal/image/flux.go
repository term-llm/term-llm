package image

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mediautil"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

const (
	fluxBaseURL = "https://api.bfl.ai/v1"
)

var (
	fluxDefaultGenerateModel = config.DefaultImageFluxModel
	fluxDefaultEditModel     = config.DefaultImageFluxEditModel
	// Whole-response timing belongs to the paid operation context, not the client.
	fluxHTTPClient = &http.Client{}
)

// FluxProvider implements ImageProvider using Black Forest Labs' Flux API
type FluxProvider struct {
	apiKey     string
	model      string // model override (empty = use defaults)
	headers    map[string]string
	baseURL    string
	pinPolling bool // An explicit factory root pins API polling, even if equal to the default.
}

func NewFluxProvider(apiKey, model string) *FluxProvider {
	return &FluxProvider{apiKey: apiKey, model: model, baseURL: fluxBaseURL}
}

func (p *FluxProvider) Name() string {
	return "Flux"
}

func (p *FluxProvider) SupportsEdit() bool {
	return true
}

func (p *FluxProvider) SupportsMultiImage() bool {
	return false
}

func (p *FluxProvider) Generate(ctx context.Context, req GenerateRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	ar := req.AspectRatio
	if ar == "" {
		ar = "1:1"
	}
	genReq := fluxGenerateRequest{
		Prompt:      req.Prompt,
		AspectRatio: ar,
	}

	model := p.model
	if model == "" {
		model = fluxDefaultGenerateModel
	}
	endpoint := p.baseURL + "/" + url.PathEscape(model)

	pollingURL, err := p.submitRequest(ctx, endpoint, genReq)
	if err != nil {
		return nil, err
	}

	return p.pollAndDownload(ctx, pollingURL)
}

func (p *FluxProvider) Edit(ctx context.Context, req EditRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	// Flux only supports single image editing
	if len(req.InputImages) == 0 {
		return nil, fmt.Errorf("no input image provided")
	}
	if len(req.InputImages) > 1 {
		return nil, fmt.Errorf("Flux only supports single image editing, got %d images", len(req.InputImages))
	}

	inputImg := req.InputImages[0]

	// Create data URI for input image
	mimeType := getMimeType(inputImg.Path)
	dataURI := fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(inputImg.Data))

	editReq := fluxKontextRequest{
		Prompt:       req.Prompt,
		InputImage:   dataURI,
		OutputFormat: "png",
	}

	model := p.model
	if model == "" {
		model = fluxDefaultEditModel
	}
	endpoint := p.baseURL + "/" + url.PathEscape(model)

	pollingURL, err := p.submitRequest(ctx, endpoint, editReq)
	if err != nil {
		return nil, err
	}

	return p.pollAndDownload(ctx, pollingURL)
}

func (p *FluxProvider) submitRequest(ctx context.Context, endpoint string, reqBody any) (string, error) {
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(jsonBody))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-key", p.apiKey)

	resp, err := proxyclient.Do(providerhttp.WithHeaders(fluxAuthenticatedClient(), p.baseURL, false, p.headers), httpReq)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", providerhttp.NewStatusError("", resp, body)
	}

	var taskResp fluxTaskResponse
	if err := json.Unmarshal(body, &taskResp); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	return p.pollURL(taskResp.PollingURL)
}

// pollURL preserves BFL regional endpoints for the default API, but never
// sends a provider key to a URL outside the trusted BFL polling API.
func (p *FluxProvider) pollURL(raw string) (string, error) {
	poll, err := url.Parse(raw)
	if err != nil || poll.Path == "" || poll.Fragment != "" || poll.User != nil {
		return "", fmt.Errorf("invalid Flux polling URL")
	}
	if p.pinPolling || p.baseURL != fluxBaseURL {
		return p.baseURL + "/get_result?" + poll.RawQuery, nil
	}
	host := strings.ToLower(poll.Hostname())
	if poll.Scheme != "https" || !strings.HasSuffix(host, ".bfl.ai") || host == ".bfl.ai" || (poll.Port() != "" && poll.Port() != "443") || (poll.EscapedPath() != "/v1/get_result" && poll.EscapedPath() != "/get_result") {
		return "", fmt.Errorf("invalid Flux polling URL")
	}
	return poll.String(), nil
}

// fluxAuthenticatedClient prevents x-key being forwarded by redirects to a
// different origin, including redirects from a configured gateway.
func fluxAuthenticatedClient() *http.Client {
	client := *fluxHTTPClient
	previous := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && (req.URL.Scheme != via[0].URL.Scheme || !strings.EqualFold(req.URL.Host, via[0].URL.Host)) {
			return fmt.Errorf("Flux API redirect to a different origin")
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return &client
}

func (p *FluxProvider) pollAndDownload(ctx context.Context, pollingURL string) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	const (
		initialBackoff    = time.Second // Start with 1 second
		maxBackoff        = 5 * time.Second
		backoffMultiplier = 1.5
	)

	backoff := initialBackoff

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		httpReq, err := http.NewRequestWithContext(ctx, "GET", pollingURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create poll request: %w", err)
		}
		httpReq.Header.Set("x-key", p.apiKey)

		// Regional BFL polls retain the existing vendor key binding, but gateway
		// headers are sent only inside the configured API root.
		resp, err := proxyclient.Do(providerhttp.WithHeaders(fluxAuthenticatedClient(), p.baseURL, false, p.headers), httpReq)
		if err != nil {
			return nil, fmt.Errorf("poll request failed: %w", err)
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read poll response: %w", err)
		}

		var pollResp fluxPollResponse
		if err := json.Unmarshal(body, &pollResp); err != nil {
			return nil, fmt.Errorf("failed to parse poll response: %w", err)
		}

		switch pollResp.Status {
		case "Ready":
			if pollResp.Result == nil || pollResp.Result.Sample == "" {
				return nil, fmt.Errorf("no image URL in result")
			}
			return p.downloadImage(ctx, pollResp.Result.Sample)
		case "Pending", "Processing":
			if err := fluxPollWait(ctx, backoff); err != nil {
				return nil, fmt.Errorf("Flux wait ended; remote outcome unknown: %w", err)
			}
			// Exponential backoff with cap
			backoff = time.Duration(float64(backoff) * backoffMultiplier)
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		default:
			return nil, fmt.Errorf("unexpected status: %s (body: %s)",
				providerhttp.DiagnosticText(resp, pollResp.Status), providerhttp.DiagnosticText(resp, string(body)))
		}
	}
}

func (p *FluxProvider) downloadImage(ctx context.Context, url string) (*ImageResult, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create download request: %w", err)
	}

	resp, err := fluxHTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, providerhttp.NewStatusErrorMessagef(resp, nil, "download failed with status %d", resp.StatusCode)
	}

	imageData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}

	return &ImageResult{
		Data:     imageData,
		MimeType: "image/png",
	}, nil
}

// Flux API types
type fluxGenerateRequest struct {
	Prompt      string `json:"prompt"`
	AspectRatio string `json:"aspect_ratio,omitempty"`
}

type fluxKontextRequest struct {
	Prompt       string `json:"prompt"`
	InputImage   string `json:"input_image,omitempty"`
	OutputFormat string `json:"output_format,omitempty"`
}

type fluxTaskResponse struct {
	ID         string `json:"id"`
	PollingURL string `json:"polling_url"`
}

type fluxPollResponse struct {
	Status string          `json:"status"`
	Result *fluxPollResult `json:"result,omitempty"`
}

type fluxPollResult struct {
	Sample string `json:"sample"`
}

// Separate poll cadence from the paid operation deadline. The cadence must not
// become a fixed attempt-count lifetime limit for slow jobs.
var fluxPollWait = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
