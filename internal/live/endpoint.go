package live

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
)

// WebSocket/full-endpoint settings retain their existing URL contract and are
// resolved only when starting a session, never by readiness/UI bootstrap.
func resolveLiveEndpoint(path, raw, fallback string) (string, error) {
	value, err := config.Cred(raw).Resolve()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if strings.TrimSpace(value) == "" {
		if strings.TrimSpace(raw) != "" {
			return "", fmt.Errorf("%s resolved to an empty endpoint", path)
		}
		return fallback, nil
	}
	return value, nil
}

// resolveLiveHeaders filters adapter-owned fields before resolving deferred
// values. The shared config resolver validates the resolved header values.
func resolveLiveHeaders(raw map[string]string, kind providerspec.Type, reserved ...string) (map[string]string, error) {
	filtered, err := providerhttp.NormalizeHeaders(raw, append(providerspec.ManagedHeaders(kind), reserved...)...)
	if err != nil {
		return nil, err
	}
	return config.ResolveHeaderValues(filtered)
}
