package configured

import (
	"errors"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/classify/backends"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/stallguard"
)

// New returns nil if no plausible classifier is configured. Endpoint and
// credential resolution and backend creation are deferred to the first review.
func New(cfg *config.Config, factory backends.Factory) *stallguard.Gate {
	if cfg == nil || cfg.StallGuard.Validate() != nil {
		return nil
	}
	settings := cfg.StallGuard
	provider, err := cfg.Classify.ResolveProvider(settings.Provider)
	if err != nil || !provider.CredentialsConfigured() {
		return nil
	}
	budget := time.Duration(settings.TimeoutMS) * time.Millisecond
	return stallguard.New(func() (classify.Backend, error) {
		conn, err := backends.Resolve(provider, backends.Overrides{Timeout: budget})
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(conn.APIKey) == "" {
			return nil, errors.New("classifier credential unavailable")
		}
		return factory(conn)
	}, provider.Model, budget)
}
