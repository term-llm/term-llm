package moneytimeline

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// Backfill uses an independent non-waiting SQLite writer. The caller can join
// the loop at shutdown. No raw decoding holds a write lock.
func Backfill(ctx context.Context, path string) {
	// Only one warmer may replace a slot in chunks. This lock is never taken
	// by the proxy ledger or the read path.
	unlock, err := warmerLock(ctx, path+".rollup.lock")
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("proxy: timeline warmer not started: %v", err)
		}
		return
	}
	defer unlock()
	db, err := OpenWarmer(path)
	if err != nil {
		log.Printf("proxy: open timeline warmer: %v", err)
		return
	}
	defer db.Close()
	var failures warmerFailures
	for ctx.Err() == nil {
		w, err := StageSlot(ctx, db, time.Now())
		delay := time.Second
		if err == nil && w != nil {
			var longest time.Duration
			longest, err = w.Persist(ctx, db)
			if err == nil && longest > warmerTxBudget {
				log.Printf("proxy: timeline warmer exceeded %s transaction budget: %s", warmerTxBudget, longest)
				delay = time.Second
			} else {
				delay = time.Millisecond // Yield even when migrating an entire ledger.
			}
		}
		if ctx.Err() != nil {
			return
		}
		if backoff := failures.record(err, time.Now(), log.Printf); backoff > 0 {
			delay = backoff
		}
		if !wait(ctx, delay) {
			return
		}
	}
}

const maxWarmerBackoff = 30 * time.Second

func warmerLock(ctx context.Context, path string) (func() error, error) {
	for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, maxWarmerBackoff) {
		unlock, err := filelock.TryLock(path)
		if !errors.Is(err, filelock.ErrContended) {
			return unlock, err
		}
		if !wait(ctx, delay) {
			break
		}
	}
	return nil, ctx.Err()
}

type warmerFailures struct {
	count int
	since time.Time
	delay time.Duration
}

// Treat SQLite contention like other failures: back off without repeatedly
// logging, but make a stalled warmer and its eventual recovery visible.
func (f *warmerFailures) record(err error, now time.Time, logf func(string, ...any)) time.Duration {
	if err != nil {
		if f.count == 0 {
			logf("proxy: timeline warmer stalled: %v", err)
			f.since = now
			f.delay = time.Second
		} else {
			f.delay = min(f.delay*2, maxWarmerBackoff)
		}
		f.count++
		return f.delay
	}
	if f.count > 0 {
		logf("proxy: timeline warmer recovered after %d failures over %s", f.count, now.Sub(f.since).Round(time.Millisecond))
		*f = warmerFailures{}
	}
	return 0
}

// OpenWarmer creates a private reader/writer connection; a busy main writer
// wins immediately and a staging read never occupies an admission connection.
func OpenWarmer(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", sqliteutil.FileURI(path)+"?mode=rw&_pragma=busy_timeout(0)&_pragma=synchronous(NORMAL)")
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type slotUnit struct {
	identity
	currency   string
	counters   bool
	source     *Aggregate // per-currency evidence and first label
	projection int
}

// StagedSlot is a read snapshot awaiting a revision-checked write. A trigger
// replaces the revision on every mutation, including dirty-clean-dirty (ABA).
type StagedSlot struct {
	slot  int64
	rev   []byte
	units []slotUnit
}

// StageSlot selects the newest dirty interval that ended at least 3 minutes ago.
func StageSlot(ctx context.Context, read *sql.DB, now time.Time) (*StagedSlot, error) {
	tx, err := read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	w := &StagedSlot{}
	err = tx.QueryRowContext(ctx, `SELECT slot,revision FROM money_rollup_dirty WHERE slot<? ORDER BY slot DESC LIMIT 1`, slotFor(now.Add(-3*time.Minute).UnixMilli())).Scan(&w.slot, &w.rev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	groups := map[identity]*Aggregate{}
	total := NewAggregate("")
	if err = rawRows(ctx, tx, slotBounds(w.slot), func(r rawRow) error {
		key, label := r.identity()
		a := groups[key]
		if a == nil {
			a = NewAggregate("")
			a.setLabel(label, firstRow{r.ms, r.id})
			groups[key] = a
		}
		AccumulateRecord(a, r.rec, nil)
		AccumulateRecord(total, r.rec, nil)
		return nil
	}); err != nil {
		return nil, err
	}
	for key, a := range groups {
		w.addUnits(key, a, 0)
	}
	// Daily-total calendar reads use a much narrower slot projection. It is
	// invalidated by the same slot revision, including when a slot is empty.
	if len(groups) > 0 {
		w.addUnits(identity{}, total, 1)
	}
	return w, nil
}

func (w *StagedSlot) addUnits(key identity, a *Aggregate, projection int) {
	first := true
	add := func(c string) {
		w.units = append(w.units, slotUnit{identity: key, currency: c, source: a, counters: first, projection: projection})
		first = false
	}
	for c := range a.Cost {
		add(c)
	}
	for c := range a.planCost {
		if _, ok := a.Cost[c]; !ok {
			add(c)
		}
	}
	if first {
		add("")
	}
}

const writeChunk = 64
const placeUnit = "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)"
const warmerTxBudget = 50 * time.Millisecond

// Persist replaces a slot in bounded transactions. Large slots remain dirty
// throughout all chunks, so readers never see incomplete rollups. Each chunk
// rechecks the snapshot revision before touching derived data, bounds its
// pre-commit statements to warmerTxBudget (WithImmediateMigrationTx lets COMMIT
// finish once the callback succeeds before the deadline), and returns the
// longest end-to-end write transaction, including COMMIT, for Backfill backoff
// and the performance harness.
func (w *StagedSlot) Persist(ctx context.Context, db *sql.DB) (time.Duration, error) {
	var longest time.Duration
	cleanup := true
	for offset := 0; ; {
		// Form arguments before acquiring the write lock.
		end := min(len(w.units), offset+writeChunk)
		args := make([]any, 0, (end-offset)*24)
		for _, unit := range w.units[offset:end] {
			args = unit.args(args, w.slot)
		}
		query := "INSERT OR REPLACE INTO money_rollup VALUES " + strings.TrimSuffix(strings.Repeat(placeUnit+",", end-offset), ",")
		txnCtx, cancel := context.WithTimeout(ctx, warmerTxBudget)
		start := time.Now()
		var done, stale bool
		err := sqliteutil.WithImmediateMigrationTx(txnCtx, db, func(tx sqliteutil.Executor) error {
			var rev []byte
			err := tx.QueryRow(`SELECT revision FROM money_rollup_dirty WHERE slot=?`, w.slot).Scan(&rev)
			stale = errors.Is(err, sql.ErrNoRows) || err == nil && !bytes.Equal(rev, w.rev)
			if stale {
				return nil
			}
			if err != nil {
				return err
			}
			if cleanup {
				n, err := deleteRollupChunk(tx, w.slot)
				if err != nil || n == writeChunk {
					return err
				}
				cleanup = false
			}
			if len(args) > 0 {
				if _, err = tx.Exec(query, args...); err != nil {
					return err
				}
			}
			done = end == len(w.units)
			if done {
				_, err = tx.Exec(`DELETE FROM money_rollup_dirty WHERE slot=?`, w.slot)
			}
			return err
		})
		longest = max(longest, time.Since(start))
		cancel()
		if err != nil || done || stale {
			return longest, err
		}
		if !cleanup {
			offset = end
		}
		if !wait(ctx, time.Millisecond) {
			return longest, ctx.Err()
		}
	}
}

func deleteRollupChunk(tx sqliteutil.Executor, slot int64) (int64, error) {
	// Explicit projection predicates keep cleanup on primary-key spans.
	r, err := tx.Exec(`DELETE FROM money_rollup WHERE (projection,slot,client,provider,model,currency) IN
 (SELECT projection,slot,client,provider,model,currency FROM money_rollup WHERE (projection,slot) IN ((0,?),(1,?)) LIMIT ?)`, slot, slot, writeChunk)
	if err != nil {
		return 0, fmt.Errorf("replace timeline rollup: %w", err)
	}
	return r.RowsAffected()
}

func (u slotUnit) args(out []any, slot int64) []any {
	a, c := u.source, u.currency
	out = append(out, slot, u.client, u.provider, u.model, c, a.first.ms, a.first.id, a.Label)
	p, known := a.planCost[c]
	out = append(out, a.Cost[c], a.costCount[c], a.Estimated[c], p.micros, p.complete, known)
	if u.counters {
		return append(out, a.Tokens, a.TokenParts.Input, a.TokenParts.Output, a.TokenParts.CacheRead, a.TokenParts.CacheWrite, a.tokenCount, a.UnknownCost, a.UnknownTokens, a.Plan, u.projection)
	}
	return append(out, 0, 0, 0, 0, 0, 0, 0, 0, 0, u.projection)
}
