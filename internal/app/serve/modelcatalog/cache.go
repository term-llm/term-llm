package modelcatalog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	defaultFreshFor = 15 * time.Minute
	outdatedFor     = 30 * time.Second
)

// ErrOutdated comes with usable rows that the provider could not refresh.
var ErrOutdated = errors.New("couldn't refresh the model list, using the last one")

func FreshFor(cfg *config.Config, provider string) time.Duration {
	if seconds := llm.ProviderSpec(cfg, provider).ModelListFreshSeconds; seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultFreshFor
}

// ListFunc lists models and reports whether the rows are current.
type ListFunc func(context.Context) (rows []core.ModelInfo, current bool, err error)

// List asks a provider for its models.
func List(ctx context.Context, provider core.Provider) ([]core.ModelInfo, bool, error) {
	var rows []core.ModelInfo
	current, err := true, llm.ErrListModelsUnsupported
	switch lister := provider.(type) {
	case interface {
		ListModelsWithFreshness(context.Context) ([]core.ModelInfo, bool, error)
	}:
		rows, current, err = lister.ListModelsWithFreshness(ctx)
	case interface {
		ListModels(context.Context) ([]core.ModelInfo, error)
	}:
		rows, err = lister.ListModels(ctx)
	}
	if err == nil {
		err = ctx.Err()
	}
	return rows, current, err
}

type rowEntry struct {
	rows      []core.ModelInfo
	expiresAt time.Time
}

// RowCache keeps the last listing for each key. The zero value is ready to use.
type RowCache struct {
	mu      sync.Mutex
	entries map[string]rowEntry
	shared  singleflight.Group
}

func (c *RowCache) Store(key string, rows []core.ModelInfo, now time.Time, ttl time.Duration) {
	if len(rows) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]rowEntry)
	}
	c.entries[key] = rowEntry{slices.Clone(rows), now.Add(ttl)}
}

// Snapshot borrows immutable rows and reports whether they are fresh. Expired
// rows stay available to callers whose refresh fails.
func (c *RowCache) Snapshot(key string, now time.Time) ([]core.ModelInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	return entry.rows, now.Before(entry.expiresAt)
}

func (c *RowCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// Refresh returns fresh rows, listing them if needed. A failed listing returns
// the last rows with the error.
func (c *RowCache) Refresh(ctx context.Context, key string, ttl time.Duration, list ListFunc) ([]core.ModelInfo, error) {
	rows, fresh := c.Snapshot(key, time.Now())
	if fresh {
		return slices.Clone(rows), nil
	}
	listed, current, err := list(ctx)
	if err != nil {
		return slices.Clone(rows), err
	}
	if !current {
		if len(rows) > 0 {
			listed = rows
		}
		ttl, err = min(ttl, outdatedFor), ErrOutdated
	}
	c.Store(key, listed, time.Now(), ttl)
	return slices.Clone(listed), err
}

// RefreshShared is Refresh with one listing for concurrent callers. The listing
// outlives a caller that gives up on it.
func (c *RowCache) RefreshShared(ctx context.Context, key string, ttl time.Duration, list ListFunc) ([]core.ModelInfo, error) {
	rows, fresh := c.Snapshot(key, time.Now())
	if fresh {
		return slices.Clone(rows), nil
	}
	listing := c.shared.DoChan(key, func() (any, error) {
		return c.Refresh(context.WithoutCancel(ctx), key, ttl, list)
	})
	select {
	case <-ctx.Done():
		return slices.Clone(rows), ctx.Err()
	case result := <-listing:
		listed, _ := result.Val.([]core.ModelInfo)
		return slices.Clone(listed), result.Err
	}
}
