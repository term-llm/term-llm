package llm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestGeminiRefreshBackoffExpires(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		list := func(ctx context.Context) ([]core.ModelInfo, error) {
			calls++
			if calls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []core.ModelInfo{{ID: "recovered"}}, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := ListGeminiModelsForRefresh(ctx, "test-key", list); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first probe: %v", err)
		}
		time.Sleep(geminiCatalogRetryInterval - time.Millisecond)
		if _, err := ListGeminiModelsForRefresh(t.Context(), "test-key", list); err == nil || calls != 1 {
			t.Fatalf("within backoff: calls=%d err=%v", calls, err)
		}
		time.Sleep(time.Millisecond)
		if models, err := ListGeminiModelsForRefresh(t.Context(), "test-key", list); err != nil || calls != 2 || len(models) != 1 {
			t.Fatalf("after backoff: models=%v calls=%d err=%v", models, calls, err)
		}
	})
}

func TestGeminiRefreshCallerCancellationDoesNotBackOff(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := ListGeminiModelsForRefresh(ctx, "test-key", func(context.Context) ([]core.ModelInfo, error) {
		cancel()
		return nil, errors.New("transport interrupted")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted probe: %v", err)
	}
	_, err = ListGeminiModelsForRefresh(t.Context(), "test-key", func(context.Context) ([]core.ModelInfo, error) {
		return []core.ModelInfo{{ID: "available"}}, nil
	})
	if err != nil {
		t.Fatalf("retry after cancellation: %v", err)
	}
}
