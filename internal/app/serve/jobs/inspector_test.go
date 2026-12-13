package jobs

import (
	"slices"
	"strings"
	"testing"
)

// The inspector must omit large payloads while sharing the v2 row scanners.
// A changed column order can silently put values into the wrong fields.
func TestInspectorProjectionMatchesScannerOrder(t *testing.T) {
	db := newJobsV2ManagerWithoutLoops(t).db
	for _, tc := range []struct{ table, projection, columns string }{
		{"jobs_v2", inspectorJobColumns, jobColumns},
		{"job_runs_v2", inspectorSummaryColumns, RunSummaryColumns},
	} {
		rows, err := db.QueryContext(t.Context(), "SELECT "+tc.projection+" FROM "+tc.table+" LIMIT 0")
		if err != nil {
			t.Fatal(err)
		}
		names, err := rows.Columns()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Split(tc.columns, ", "); !slices.Equal(names, want) {
			t.Errorf("%s: inspector columns %q; want %q", tc.table, names, want)
		}
	}
}
