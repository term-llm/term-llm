package moneytimeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"modernc.org/sqlite"
)

func rollupFixture(t *testing.T) *sql.DB {
	t.Helper()
	return rollupFixtureAt(t, filepath.Join(t.TempDir(), "timeline.db"))
}

func rollupFixtureAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	execRollup(t, db, `CREATE TABLE money_history(request_id TEXT PRIMARY KEY,started INTEGER NOT NULL,caller TEXT NOT NULL,route TEXT NOT NULL,data TEXT NOT NULL);
 CREATE INDEX money_history_started ON money_history(started,request_id);`+RollupSchemaV12)
	return db
}
func execRollup(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}
func warmAll(t *testing.T, db *sql.DB) {
	t.Helper()
	for stage := stageTestSlot(t, db); stage != nil; stage = stageTestSlot(t, db) {
		persistTestSlot(t, db, stage)
	}
}
func stageTestSlot(t *testing.T, db *sql.DB) *StagedSlot {
	t.Helper()
	stage, err := StageSlot(t.Context(), db, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return stage
}
func persistTestSlot(t *testing.T, db *sql.DB, stage *StagedSlot) {
	t.Helper()
	if _, err := stage.Persist(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}
func fixtureMoney(seed int) MoneyRecord {
	amount := int64(1 + seed%700)
	model := fmt.Sprintf("m%d", seed%4)
	currency := []string{"USD", "AUD", "EUR"}[seed%3]
	money := pricing.Money{Billing: "pay_as_you_go", Kind: "charged", Amount: &amount, Currency: currency, Source: "fixture", AsOf: "2026-10-01"}
	usage := &usagetap.ObservedUsage{Protocol: usagetap.Messages, Usage: usagetap.Usage{Input: amount, Output: 2, CachedInput: 3, CacheWrite: 4, Source: usagetap.Reported, Model: model}}
	switch seed % 7 {
	case 0:
		money.Kind = "estimated_floor"
	case 1:
		money = pricing.Money{Billing: "plan", Kind: "included", APIEquivalent: &pricing.APIEquivalent{Kind: "estimated", Amount: &amount, Currency: currency, Model: model, Source: "fixture", AsOf: "2026-10-01"}}
	case 2:
		money = pricing.Money{Billing: "unspecified", Kind: "unmeasured"}
		usage = nil
	case 3:
		money.Amount = new(int64)
	case 4:
		usage.Usage.Ambiguous = true
	}
	return MoneyRecord{DeviceID: fmt.Sprintf("d%d", seed%3), Device: fmt.Sprintf("historical label %d", seed), Tag: fmt.Sprintf("tag%d", seed%2), Provider: fmt.Sprintf("p%d", seed%2), Money: money, Usage: usage}
}
func insertRollup(t *testing.T, db *sql.DB, id string, stamp int64, seed int) {
	t.Helper()
	data, err := json.Marshal(fixtureMoney(seed))
	if err != nil {
		t.Fatal(err)
	}
	execRollup(t, db, "INSERT INTO money_history VALUES(?,?,'fallback-client','fallback-route',?)", id, stamp, string(data))
}

func TestTimelineRollupRawParity(t *testing.T) {
	db := rollupFixture(t)
	base := time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(1, 42))
	// Vary timestamps, including exact boundaries, first-label ties, corrupt
	// evidence, both comparison windows and DST transitions.
	for i := range 550 {
		stamp := base.UnixMilli() + int64(rng.IntN(19*24*4))*SlotMillis + int64(rng.IntN(3))
		insertRollup(t, db, fmt.Sprintf("%04d", i), stamp, rng.IntN(45))
		if i%47 == 0 {
			execRollup(t, db, "INSERT INTO money_history VALUES(?,?,'fallback-client','fallback-route','{')", fmt.Sprintf("bad%d", i), stamp)
		}
	}
	type check struct {
		chart Response
		group string
		scope Scope
		want  Response
	}
	var checks []check
	for _, zone := range []string{"Australia/Sydney", "America/New_York", "Asia/Kolkata", "Asia/Kathmandu"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 11, 1, 13, 7, 0, 500000, loc)
		for _, sel := range []Selection{{Range: "today"}, {Range: "7d"}, {Range: "custom", From: "2026-10-29", To: "2026-10-31"}, {Range: "custom", From: "2026-08-30", To: "2026-11-01"}} {
			for _, group := range []string{"total", "model", "provider", "client"} {
				for _, scope := range []Scope{nil, {"client": "d1\x00tag1", "provider": "p1"}, {"model": "model:"}} {
					chart, err := sel.Calendar(now, loc)
					if err != nil {
						t.Fatal(err)
					}
					want, err := Read(t.Context(), db, chart, group, scope)
					if err != nil {
						t.Fatal(err)
					}
					// Read mutates the supplied bucket slice.
					chart, err = sel.Calendar(now, loc)
					if err != nil {
						t.Fatal(err)
					}
					checks = append(checks, check{chart, group, scope, want})
				}
			}
		}
	}
	compare := func(phase string) {
		t.Helper()
		for _, tc := range checks {
			got, err := Read(t.Context(), db, tc.chart, tc.group, tc.scope)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				a, _ := json.Marshal(got)
				b, _ := json.Marshal(tc.want)
				t.Fatalf("%s: %v %s %s %v\ngot %s\nwant %s", phase, err, tc.chart.Range, tc.group, tc.scope, a, b)
			}
		}
	}
	warmAll(t, db)
	compare("clean")
	execRollup(t, db, `UPDATE money_history SET data=data WHERE started/900000%4=0`)
	compare("mixed")
}

func TestTimelineRollupInvalidationAndWarmerRace(t *testing.T) {
	db := rollupFixture(t)
	now := time.Date(2026, 11, 1, 12, 27, 0, 0, time.UTC)
	first := now.Add(-2 * time.Hour).Truncate(15 * time.Minute).UnixMilli()
	cv := func() Response {
		chart, _ := New(now, time.UTC, "today")
		got, err := Read(t.Context(), db, chart, "total", nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	compareAfterWarm := func(got Response) {
		t.Helper()
		warmAll(t, db)
		if want := cv(); !reflect.DeepEqual(got, want) {
			t.Fatal("warmer changed visible evidence")
		}
	}
	insertRollup(t, db, "a", first, 8)
	a := cv()
	stale := stageTestSlot(t, db)
	compareAfterWarm(a)
	// Complete dirty→clean→dirty while an older reader holds a staged copy.
	execRollup(t, db, `UPDATE money_history SET started=started+900000 WHERE request_id='a'`)
	insertRollup(t, db, "b", first, 19)
	b := cv()
	if reflect.DeepEqual(a.Buckets, b.Buckets) {
		t.Fatal("update/insert invisible before warmer")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := stale.Persist(context.Background(), db)
		if err != nil {
			t.Error(err)
		}
	}()
	<-done
	if got := cv(); !reflect.DeepEqual(got, b) {
		t.Fatal("stale warmer overwrote repaired evidence")
	}
	compareAfterWarm(b)
	execRollup(t, db, `DELETE FROM money_history WHERE request_id='a'`)
	c := cv()
	if reflect.DeepEqual(b.Buckets, c.Buckets) {
		t.Fatal("delete invisible before warmer")
	}
	compareAfterWarm(c)
}

func TestTimelineColdReadRejectsCombinedBudgetBeforeFetchingData(t *testing.T) {
	db := rollupFixture(t)
	now := time.Date(2026, 11, 30, 1, 1, 0, 0, time.UTC)
	chart, err := New(now, time.UTC, "today")
	if err != nil {
		t.Fatal(err)
	}
	prev, _ := chart.PreviousWindow()
	// Neither window is individually over budget. Include rows in each dirty
	// window's full slots and partial end, as well as rows past the cutoff.
	for i, stamp := range []time.Time{chart.Start, chart.End, prev, prev.Add(time.Hour), chart.End.Add(time.Millisecond)} {
		count := maxRawRows / 4
		if i == 0 {
			count++
		}
		execRollup(t, db, `WITH RECURSIVE rows(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM rows WHERE i<?)
 INSERT INTO money_history SELECT ?||i,?,'','','{}' FROM rows`, count, fmt.Sprintf("%d-", i), stamp.UnixMilli())
	}
	// Forbid accessing the JSON column, even during query preparation. A
	// decoder-first read fails authorization instead of returning ErrWarming.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(raw any) error {
		return raw.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthRead && table == "money_history" && column == "data" {
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		})
	})
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(t.Context(), db, chart, "total", nil); !errors.Is(err, ErrWarming) {
		t.Fatalf("cold raw budget: got %v, want ErrWarming without JSON access", err)
	}
}

func TestTimelineRawPreflightUsesCoveringIndex(t *testing.T) {
	db := rollupFixture(t)
	for _, from := range []string{edgeRawFrom, dirtyRawFrom} {
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+countRaw+from+limitRaw, 1, 10, 20)
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "USING COVERING INDEX money_history_started (started>? AND started<?)") {
			t.Fatalf("expected a covering timestamp seek, got:\n%s", plan)
		}
	}
}

func TestTimelineRollupSQLIntegerOverflowDoesNotFailRead(t *testing.T) {
	db := rollupFixture(t)
	const slot = 1_900_000
	data, err := json.Marshal(MoneyRecord{Money: pricing.Money{Billing: "pay_as_you_go", Kind: "charged", Currency: "USD", Source: "fixture", AsOf: "2026-10-12", Amount: new(maxMoneyMicros)}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 1030 {
		// Distinct clients give every row a price at the JSON limit. The model
		// grouping exceeds SQLite's int64 range as well as the JSON money limit.
		if _, err := tx.Exec(`INSERT INTO money_history VALUES(?,?,?,'p',?)`, i, slot*SlotMillis, i, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	warmAll(t, db)
	chart, err := New(time.UnixMilli(slot*SlotMillis).Add(time.Hour), time.UTC, "today")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Read(t.Context(), db, chart, "model", nil)
	if err != nil {
		t.Fatal(err)
	}
	var count int64
	for _, b := range got.Buckets {
		for _, s := range b.Series {
			count += s.UnknownCost
			for _, c := range s.Costs {
				if c.Micros > maxMoneyMicros {
					t.Fatal("inexact price emitted")
				}
			}
		}
	}
	if count != 1030 {
		t.Fatalf("overflow coverage: %d", count)
	}
}
