package modelcatalog

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestOutdatedListingKeepsTheLastRowsAndRetriesSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c RowCache
		answer, current, calls := "live", true, 0
		list := func(context.Context) ([]core.ModelInfo, bool, error) {
			calls++
			return []core.ModelInfo{{ID: answer}}, current, nil
		}
		rows, err := c.Refresh(t.Context(), "p", time.Hour, list)
		must.NoErr(t, err)
		if rows[0].ID != "live" {
			t.Fatalf("rows = %+v", rows)
		}

		time.Sleep(2 * time.Hour)
		answer, current = "built-in", false
		rows, err = c.Refresh(t.Context(), "p", time.Hour, list)
		if !errors.Is(err, ErrOutdated) || rows[0].ID != "live" {
			t.Fatalf("outdated refresh = %+v, %v; want the last rows and ErrOutdated", rows, err)
		}

		time.Sleep(time.Minute)
		answer, current = "newer", true
		rows, err = c.Refresh(t.Context(), "p", time.Hour, list)
		must.NoErr(t, err)
		if rows[0].ID != "newer" || calls != 3 {
			t.Fatalf("rows after recovery = %+v in %d calls", rows, calls)
		}
	})
}
