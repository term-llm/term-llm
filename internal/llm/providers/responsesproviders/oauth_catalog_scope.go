package responsesproviders

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// CachedScopedOAuthModels reads a known, direct catalog without refreshing
// credentials or falling back to another account's catalog. The configured
// headers must already be resolved. Copilot's session endpoint is only known
// after a token exchange, so its private cache is not available here.
func CachedScopedOAuthModels(kind providerspec.Type, name, root string, headers map[string]string) []ModelInfo {
	root = strings.TrimRight(root, "/")
	if _, delegated := proxyclient.Lookup(root); delegated {
		return nil
	}
	switch kind {
	case providerspec.TypeChatGPT:
		creds, err := credentials.GetChatGPTCredentials()
		if err != nil {
			return nil
		}
		p := ChatGPTProvider{baseURL: root, creds: creds}
		if err := p.SetConfiguredHeaders(headers); err != nil {
			return nil
		}
		cached, _ := p.loadDirectCatalog()
		return resolveChatGPTModels(name, cached.Models)
	case providerspec.TypeGrok:
		creds, err := credentials.GetGrokCredentials()
		if err != nil {
			return nil
		}
		p := GrokProvider{baseURL: root, creds: creds}
		if err := p.SetConfiguredHeaders(headers); err != nil {
			return nil
		}
		cached, _ := p.directCatalogScope().load()
		return cached.Models
	default:
		return nil
	}
}

func (p *ChatGPTProvider) directCatalogFile() string {
	if p.baseURL == "" && len(p.configuredHeaders) == 0 {
		return chatGPTModelsCacheFile
	}
	endpoint := chatGPTModelsBaseURL
	if p.baseURL != "" {
		endpoint = p.baseURL + "/models"
	}
	identity := firstNonEmpty(p.creds.AccountID, p.creds.AccessToken)
	return "chatgpt-models-" + providerhttp.ScopeFingerprint([]string{"chatgpt-codex-v1", endpoint, identity, chatGPTModelsClientVersion}, p.configuredHeaders) + ".json"
}

func (p *ChatGPTProvider) loadDirectCatalog() (chatGPTModelsCache, error) {
	if _, bound := proxyclient.Lookup(p.baseURL); bound || p.creds.Delegated() {
		return chatGPTModelsCache{}, os.ErrNotExist
	}
	return loadChatGPTModelsCacheFile(p.directCatalogFile(), chatGPTModelsClientVersion, p.creds.AccountID)
}

func (p *GrokProvider) directCatalogScope() grokCatalogScope {
	if p.baseURL == "" && len(p.configuredHeaders) == 0 {
		return directGrokCatalog(p.creds.AccountID)
	}
	endpoint := grokModelsURL
	if p.baseURL != "" {
		endpoint = p.baseURL + "/models"
	}
	scope := providerhttp.ScopeFingerprint([]string{"grok-cli-v1", endpoint, p.creds.AccountID, grokProxyCompatibilityVersion}, p.configuredHeaders)
	return grokCatalogScope{file: "grok-models-" + scope + ".json", accountID: p.creds.AccountID, origin: scope}
}

// Copilot always refreshes the catalog on an explicit listing. Keep a private
// stale fallback for the exact authenticated endpoint and headers in memory,
// without repurposing the unscoped, persistent shell completion cache.
type copilotPrivateCatalog struct {
	key    string
	models []ModelInfo
}

func (p *CopilotProvider) rememberCatalog(catalog []copilotCatalogModel, err error) ([]ModelInfo, error) {
	models := copilotCatalogInfos(catalog)
	// Native headerless discovery may use any API root selected by the session.
	// ListModels has already excluded delegated routes.
	if p.overrideBaseURL == "" && len(p.configuredHeaders) == 0 {
		if err == nil && len(catalog) != 0 {
			_ = cache.WriteModelInfoCache(copilotModelCacheKey, copilotCatalogToCache(catalog))
		}
		return models, err
	}
	key := providerhttp.ScopeFingerprint([]string{"copilot-v1", p.apiBaseURL, p.creds.AccessToken}, p.inferenceConfiguredHeaders())
	if err == nil && len(models) != 0 {
		p.privateCatalog = &copilotPrivateCatalog{key: key, models: cloneChatGPTCatalog(models)}
	} else if canReuseCopilotCatalog(err) && p.privateCatalog != nil && p.privateCatalog.key == key {
		return cloneChatGPTCatalog(p.privateCatalog.models), nil
	}
	return models, err
}

func canReuseCopilotCatalog(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var status *providerhttp.StatusError
	if errors.As(err, &status) {
		return status.StatusCode >= http.StatusInternalServerError && status.StatusCode < 600
	}
	var transport net.Error
	return errors.As(err, &transport)
}
