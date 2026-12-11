package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

var timelineBenchNow = time.Date(2026, 11, 30, 14, 37, 9, 0, time.UTC)

// The slot influences the active clients, so the cardinality is representative
// (~700 joint identities/day), rather than a full Cartesian product every slot.
func benchMoneyRecord(ms int64, slot, row int) MoneyRecord {
	model := fmt.Sprintf("model-%d", (slot+row%7)%10)
	currency := []string{"USD", "USD", "EUR", "AUD"}[(slot+row%7)%4]
	amount := int64(711 + row%400)
	money := Money{Billing: "pay_as_you_go", Kind: "charged", Amount: &amount, Currency: currency, Source: "operator", AsOf: "2026-11-01", Reason: strings.Repeat("Recorded provider settlement. ", 11)}
	usage := &ObservedUsage{Protocol: usagetap.Messages, Usage: usagetap.Usage{Input: 4200, Output: 338, CachedInput: 4401, Model: model, Tier: "standard", Source: usagetap.Reported}}
	switch row % 7 {
	case 0, 1:
		money.Kind = "estimated"
		equivalent := &APIEquivalent{Kind: money.Kind, Model: model, Amount: &amount, Currency: currency, Source: money.Source, AsOf: money.AsOf, Reason: money.Reason}
		money = Money{Billing: "plan", Kind: "plan", APIEquivalent: equivalent, Reason: money.Reason}
	case 2:
		money.Kind = "estimated"
	case 3:
		money.Kind = "estimated_floor"
	case 4:
		money = Money{Billing: "pay_as_you_go", Kind: "unmeasured", Reason: money.Reason}
		usage = nil
	}
	return MoneyRecord{Started: time.UnixMilli(ms).UTC(), DeviceID: fmt.Sprintf("client-%d", (slot+row%7)%10), Device: "Workstation with a development profile", Tag: fmt.Sprintf("workspace-%d", (slot/10+row%7)%3), App: "terminal", Provider: fmt.Sprintf("provider-%d", (slot+row%7)%5), Money: money, Usage: usage}
}

func seedTimelineBench(t *testing.T, s *Service, days, perDay int) {
	t.Helper()
	start := timelineBenchNow.Truncate(24*time.Hour).AddDate(0, 0, -(days - 1)).UnixMilli()
	for day := 0; day < days; day++ {
		tx, err := s.store.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		stmt, err := tx.Prepare("INSERT INTO money_history(request_id,started,caller,route,data) VALUES(?,?,?,?,?)")
		if err != nil {
			t.Fatal(err)
		}
		var data []byte
		for j := 0; j < perDay; j++ {
			ms := start + int64(day)*86400000 + int64(j)*86400000/int64(perDay)
			data, err = json.Marshal(benchMoneyRecord(ms, int(ms/900000), j))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = stmt.Exec(day*perDay+j, ms, "caller", "route", string(data)); err != nil {
				t.Fatal(err)
			}
		}
		stmt.Close()
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func timelineBenchSamples(t *testing.T, name string, n int, run func()) {
	t.Helper()
	samples := make([]time.Duration, n)
	for i := range samples {
		start := time.Now()
		run()
		samples[i] = time.Since(start)
	}
	slices.Sort(samples)
	t.Logf("%s p50=%s min=%s max=%s n=%d", name, samples[n/2], samples[0], samples[n-1], n)
}

// Reference baseline: use the old raw-row decoder and execute the old
// range-driven SQLite JSON backfill query (the fixture has no repair candidates).
func baselineTimeline(t *testing.T, s *Service, chart moneytimeline.Response, group string) {
	t.Helper()
	ctx := context.Background()
	aggregate := func(from, through int64, bins []moneytimeline.Bucket, group string) ([]map[string]*moneytimeline.Aggregate, []string) {
		rows, err := s.store.db.QueryContext(ctx, `SELECT m.request_id FROM money_history m CROSS JOIN requests r ON r.id=m.request_id
   WHERE m.started BETWEEN ? AND ? AND CASE WHEN json_valid(m.data) THEN
   json_type(m.data)='object' AND json_type(m.data,'$.usage') IS NULL ELSE 1 END
   AND CASE WHEN json_valid(r.data) THEN EXISTS (SELECT 1 FROM json_each(r.data) j WHERE j.type='object' AND replace(lower(j.key),'ſ','s')='usage') ELSE 1 END`, from, through)
		if err != nil {
			t.Fatal(err)
		}
		if rows.Next() {
			t.Fatal("bench fixture unexpectedly requires repair")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		aggs := make([]map[string]*moneytimeline.Aggregate, max(1, len(bins)))
		currencies := map[string]bool{}
		if err := streamBaselineTimeline(ctx, s, from, through, func(ms int64, caller, route string, rec MoneyRecord) {
			i := 0
			if len(bins) > 0 {
				i = chart.BucketIndex(time.UnixMilli(ms))
				if i < 0 {
					return
				}
			}
			key, label := moneytimeline.GroupIdentity(rec, caller, route, group)
			if aggs[i] == nil {
				aggs[i] = map[string]*moneytimeline.Aggregate{}
			}
			if aggs[i][key] == nil {
				aggs[i][key] = moneytimeline.NewAggregate(label)
			}
			moneytimeline.AccumulateRecord(aggs[i][key], rec, currencies)
		}); err != nil {
			t.Fatal(err)
		}
		return aggs, moneytimeline.SortedCurrencies(currencies)
	}
	aggs, currencies := aggregate(chart.Start.UnixMilli(), chart.End.UnixMilli(), chart.Buckets, group)
	chart.Currencies = currencies
	for i := range chart.Buckets {
		chart.Buckets[i].Series = moneytimeline.BucketSeries(aggs[i], currencies)
	}
	start, end := chart.PreviousWindow()
	if earliest := proxyCount(t, s.store, `SELECT min(started) FROM money_history`); int64(earliest) <= start.UnixMilli() {
		prev, pc := aggregate(start.UnixMilli(), end.Add(-time.Nanosecond).UnixMilli(), nil, "total")
		a := prev[0]["total"]
		if a == nil {
			a = moneytimeline.NewAggregate("Total")
		}
		chart.Previous = new(moneytimeline.SeriesFromAggregate("total", a, pc))
	}
	jsonReply(httptest.NewRecorder(), 200, chart)
}

func streamBaselineTimeline(ctx context.Context, s *Service, from, through int64, visit func(int64, string, string, MoneyRecord)) error {
	rows, err := s.store.db.QueryContext(ctx, "SELECT started,caller,route,data FROM money_history WHERE started>=? AND started<=? ORDER BY started,request_id", from, through)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ms int64
		var caller, route, data string
		var rec MoneyRecord
		if err = rows.Scan(&ms, &caller, &route, &data); err != nil {
			return err
		}
		if json.Unmarshal([]byte(data), &rec) != nil {
			rec.Money = *pendingRequestMoney("unspecified")
		}
		visit(ms, caller, route, rec)
	}
	return rows.Err()
}

func TestTimelineRangeBenchmark(t *testing.T) {
	if os.Getenv("TERM_LLM_TIMELINE_BENCH") == "" {
		t.Skip("set TERM_LLM_TIMELINE_BENCH=1 for the 4M-row fixture")
	}
	ctx := context.Background()
	s := testService(t)
	// Build the same v11 fixture before timing the actual v12 migration.
	execProxySQL(t, s.store, removeProxyV13+removeProxyV12+`PRAGMA user_version=11`)
	start := time.Now()
	seedTimelineBench(t, s, 400, 10000)
	t.Logf("fixture: %s", time.Since(start))
	if os.Getenv("TERM_LLM_TIMELINE_BENCH") == "raw" {
		for _, p := range []string{"today", "7d", "30d"} {
			rawBench(t, s, moneytimeline.Selection{Range: p}, "model")
		}
		sel := benchCustomSelection()
		rawBench(t, s, sel, "model")
		sel.Grain = "day"
		rawBench(t, s, sel, "total")
		return
	}
	triggerBench(t, s, "without triggers")
	start = time.Now()
	if err := s.store.initialize(); err != nil {
		t.Fatal(err)
	}
	t.Logf("v12 migration: %s", time.Since(start))
	triggerBench(t, s, "with triggers")
	for _, p := range []string{"today", "7d"} {
		timelineBenchSamples(t, "cold "+p, 5, func() { benchTimelineSelection(t, s, moneytimeline.Selection{Range: p}, "model") })
	}
	timelineBenchSamples(t, "cold 400d model (503)", 9, func() {
		benchTimelineStatus(t, s, benchCustomSelection(), "model", http.StatusServiceUnavailable)
	})
	if os.Getenv("TERM_LLM_TIMELINE_BENCH") == "cold" {
		return
	}
	warmer, err := moneytimeline.OpenWarmer(filepath.Join(s.opts.StateDir, "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer warmer.Close()
	start = time.Now()
	var maxWrite time.Duration
	var count, retries int
	for {
		slot, err := moneytimeline.StageSlot(ctx, warmer, timelineBenchNow)
		if err != nil {
			t.Fatal(err)
		}
		if slot == nil {
			break
		}
		dur, err := slot.Persist(ctx, warmer)
		maxWrite = max(maxWrite, dur)
		if errors.Is(err, context.DeadlineExceeded) && retries < 30 {
			retries++
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		count++
		time.Sleep(time.Millisecond) // production yield
	}
	t.Logf("warmed %d slots in %s; max transaction=%s; retries=%d; rollup rows=%d", count, time.Since(start), maxWrite, retries, proxyCount(t, s.store, `SELECT count(*) FROM money_rollup`))
	for _, p := range []string{"today", "7d", "30d"} {
		timelineBenchSamples(t, "warm "+p, 9, func() { benchTimelineSelection(t, s, moneytimeline.Selection{Range: p}, "model") })
	}
	sel := benchCustomSelection()
	timelineBenchSamples(t, "warm 400d model", 9, func() { benchTimelineSelection(t, s, sel, "model") })
	sel.Grain = "day"
	timelineBenchSamples(t, "warm 400d total/day", 9, func() { benchTimelineSelection(t, s, sel, "total") })
}

func benchCustomSelection() moneytimeline.Selection {
	return moneytimeline.Selection{Range: "custom", From: timelineBenchNow.AddDate(0, 0, -399).Format(time.DateOnly), To: timelineBenchNow.Format(time.DateOnly)}
}

func rawBench(t *testing.T, s *Service, sel moneytimeline.Selection, group string) {
	timelineBenchSamples(t, "raw "+sel.Range+"/"+group+"/"+sel.Grain, 3, func() {
		chart, err := sel.Calendar(timelineBenchNow, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		baselineTimeline(t, s, chart, group)
	})
}

func benchTimelineSelection(t *testing.T, s *Service, sel moneytimeline.Selection, group string) {
	t.Helper()
	benchTimelineStatus(t, s, sel, group, http.StatusOK)
}

func benchTimelineStatus(t *testing.T, s *Service, sel moneytimeline.Selection, group string, want int) {
	t.Helper()
	q := url.Values{"range": {sel.Range}, "group": {group}, "timezone": {"UTC"}}
	for key, value := range map[string]string{"from": sel.From, "to": sel.To, "grain": sel.Grain} {
		if value != "" {
			q.Set(key, value)
		}
	}
	rec := httptest.NewRecorder()
	s.timelineAPIAt(rec, httptest.NewRequest("GET", "/_proxy/api/timeline?"+q.Encode(), nil), timelineBenchNow)
	if rec.Code != want || want == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func triggerBench(t *testing.T, s *Service, name string) {
	t.Helper()
	ctx := context.Background()
	var serial int
	timelineBenchSamples(t, name+" (1000 start/finish pairs)", 5, func() {
		for range 1000 {
			serial++
			now := timelineBenchNow.Add(time.Hour).UnixMilli()
			rec := Record{ID: fmt.Sprintf("trigger-bench-%s-%d", name, serial), Started: now, CallerID: "c", Route: "p", Outcome: "complete", Money: pendingRequestMoney("unspecified")}
			startData := []byte(`{"outcome":"unknown"}`)
			moneyData, err := marshalMoneyRecord(rec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.store.ledger.Start(ctx, ledgerPair(rec, startData, moneyData)); err != nil {
				t.Fatal(err)
			}
			if err = s.store.ledger.Finish(ctx, ledgerPair(rec, startData, moneyData)); err != nil {
				t.Fatal(err)
			}
		}
	})
}
