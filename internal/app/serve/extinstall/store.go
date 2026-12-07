package extinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	appext "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/extensions"
)

// Plans live in memory between preview, review and apply, so the files applied
// are exactly the files that were previewed and reviewed.
const (
	PlanTTL    = 15 * time.Minute
	MaxPending = 4
	// MaxPendingBytes bounds the files held by pending plans, counting an
	// update's installed copy too.
	MaxPendingBytes = 64 << 20
)

// Error kinds for approvals the request did not give.
const (
	KindRisk   = "extension_risk"
	KindAddsJS = "extension_adds_js"
)

// ErrPlanGone reports an expired, evicted or already applied plan.
var ErrPlanGone = errors.New("this preview expired; preview the extension again")

// BusyError is a request that conflicts with the plan's current state.
type BusyError struct{ Message string }

func (e *BusyError) Error() string { return e.Message }

// Pending is one previewed install or update.
type Pending struct {
	Plan      *extensions.Plan
	Check     appext.Assessment
	Reviewing bool
	Reviewed  bool
	Review    *appext.Review
	// ReviewFailed is set when the review ran and failed. Extension code can
	// cause that on purpose, so it counts as risky.
	ReviewFailed bool
	ReviewError  string
	Unavailable  bool
	created      time.Time
}

// NewPending runs the static check on plan.
func NewPending(plan *extensions.Plan) *Pending {
	return &Pending{Plan: plan, Check: appext.Assess(plan)}
}

// Risky reports whether either check found something high-severity, or the
// review failed.
func (p *Pending) Risky() bool {
	return p.Check.StaticRisky() || p.ReviewFailed || (p.Review != nil && p.Review.Risky())
}

// StartReview claims the plan's single AI review. A plan is reviewed at most
// once: a model's verdict varies between runs and the reviewed code can sway
// it, so re-running until a review comes back clean is not allowed.
func (p *Pending) StartReview() error {
	switch {
	case p.Reviewing:
		return &BusyError{"a review of this extension is already running"}
	case p.Reviewed:
		return &BusyError{"this extension was already reviewed; preview it again for a new review"}
	}
	p.Reviewing = true
	return nil
}

// RecordReview stores the AI review's outcome. A setup failure falls back to
// the static check; any other failure counts as risky. A cancelled request
// releases the review without a result, so it can be started again.
func (p *Pending) RecordReview(review *appext.Review, err error) {
	p.Reviewing = false
	if errors.Is(err, context.Canceled) {
		return
	}
	p.Reviewed = true
	switch {
	case appext.ReviewUnavailable(err):
		p.Unavailable = true
		p.ReviewError = err.Error()
	case err != nil:
		p.ReviewFailed = true
		p.ReviewError = err.Error()
	default:
		p.Review = review
	}
}

// ApplyError is an approval the apply request did not give.
type ApplyError struct {
	Kind, Message string
}

func (e *ApplyError) Error() string { return e.Message }

// CheckApply enforces the same approvals as the command line: accepting risk
// for high-severity results, and allowing JavaScript an update adds.
func (p *Pending) CheckApply(acceptRisk, allowJS bool) error {
	if p.Reviewing {
		return &BusyError{"wait for the review to finish"}
	}
	if p.Risky() && !acceptRisk {
		return &ApplyError{KindRisk, "the checks flagged high-severity issues; confirm that you accept the risk"}
	}
	if p.Plan.AddsJS() && !allowJS {
		return &ApplyError{KindAddsJS, "this update adds JavaScript; confirm that you allow it"}
	}
	return nil
}

// Store holds pending plans by random ID.
type Store struct {
	mu    sync.Mutex
	plans map[string]*Pending
	// Now overrides the clock in tests.
	Now func() time.Time
}

func (s *Store) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (p *Pending) size() int {
	n := p.Plan.Size()
	for _, b := range p.Plan.PreviousContents() {
		n += len(b)
	}
	return n
}

// Add stores p, evicting expired plans and then the oldest until it fits
// MaxPending and MaxPendingBytes. Plans under review are never evicted.
func (s *Store) Add(p *Pending) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plans == nil {
		s.plans = map[string]*Pending{}
	}
	s.expireLocked()
	if p.size() > MaxPendingBytes {
		return "", errors.New("this extension is too large to preview")
	}
	for len(s.plans) >= MaxPending || s.bytesLocked()+p.size() > MaxPendingBytes {
		if !s.evictOldestLocked() {
			return "", &BusyError{"too many extension previews are in progress; try again shortly"}
		}
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	p.created = s.clock()
	s.plans[id] = p
	return id, nil
}

func (s *Store) bytesLocked() int {
	n := 0
	for _, p := range s.plans {
		n += p.size()
	}
	return n
}

func (s *Store) evictOldestLocked() bool {
	oldest := ""
	for id, candidate := range s.plans {
		if !candidate.Reviewing && (oldest == "" || candidate.created.Before(s.plans[oldest].created)) {
			oldest = id
		}
	}
	if oldest == "" {
		return false
	}
	delete(s.plans, oldest)
	return true
}

func (s *Store) expireLocked() {
	for id, p := range s.plans {
		if !p.Reviewing && s.clock().Sub(p.created) > PlanTTL {
			delete(s.plans, id)
		}
	}
}

// With runs fn on a live plan under the store's lock.
func (s *Store) With(id string, fn func(*Pending) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	p := s.plans[id]
	if p == nil {
		return ErrPlanGone
	}
	return fn(p)
}

// Touch restarts a plan's expiry, for example after a long review.
func (p *Pending) Touch(now time.Time) { p.created = now }

// Clock returns the store's current time.
func (s *Store) Clock() time.Time { return s.clock() }

// Take removes a plan once it has been applied or discarded.
func (s *Store) Take(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.plans, id)
}

// Len reports how many plans are pending.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.plans)
}
