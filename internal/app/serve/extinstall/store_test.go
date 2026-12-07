package extinstall

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	appext "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/extensions"
)

func TestRecordReviewOutcomes(t *testing.T) {
	plan := &extensions.Plan{ID: "glow"}
	for _, tc := range []struct {
		name               string
		review             *appext.Review
		err                error
		risky, unavailable bool
	}{
		{name: "clean", review: &appext.Review{Summary: "fine"}},
		{name: "high concern", review: &appext.Review{Concerns: []appext.Concern{{Severity: "high"}}}, risky: true},
		{name: "failed", err: errors.New("prose instead of JSON"), risky: true},
		{name: "unavailable", err: fmt.Errorf("%w: no provider", appext.ErrReviewUnavailable), unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pending{Plan: plan}
			if err := p.StartReview(); err != nil {
				t.Fatal(err)
			}
			p.RecordReview(tc.review, tc.err)
			var busy *BusyError
			if err := p.StartReview(); !errors.As(err, &busy) {
				t.Fatalf("second review allowed: %v", err)
			}
			if p.Reviewing || !p.Reviewed || p.Risky() != tc.risky || p.Unavailable != tc.unavailable {
				t.Fatalf("pending = %+v", p)
			}
			err := p.CheckApply(false, false)
			var applyErr *ApplyError
			if tc.risky != errors.As(err, &applyErr) {
				t.Fatalf("CheckApply = %v", err)
			}
			if err := p.CheckApply(true, false); err != nil {
				t.Fatalf("accepted risk: %v", err)
			}
		})
	}
}

func TestStoreExpiresAndEvicts(t *testing.T) {
	now := time.Now()
	s := &Store{Now: func() time.Time { return now }}
	first, _ := s.Add(&Pending{Plan: &extensions.Plan{}})
	now = now.Add(PlanTTL + time.Second)
	if err := s.With(first, func(*Pending) error { return nil }); !errors.Is(err, ErrPlanGone) {
		t.Fatalf("expired plan: %v", err)
	}
	var ids []string
	for i := 0; i < MaxPending+2; i++ {
		now = now.Add(time.Second)
		id, err := s.Add(&Pending{Plan: &extensions.Plan{}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if s.Len() != MaxPending {
		t.Fatalf("len = %d", s.Len())
	}
	if err := s.With(ids[0], func(*Pending) error { return nil }); !errors.Is(err, ErrPlanGone) {
		t.Fatal("oldest plan was not evicted")
	}
	if err := s.With(ids[len(ids)-1], func(*Pending) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledReviewCanRestart(t *testing.T) {
	p := &Pending{Plan: &extensions.Plan{}}
	_ = p.StartReview()
	p.RecordReview(nil, context.Canceled)
	if p.Reviewed || p.Risky() {
		t.Fatalf("cancelled review recorded: %+v", p)
	}
	if err := p.StartReview(); err != nil {
		t.Fatal(err)
	}
}

func TestStoreKeepsPlansUnderReview(t *testing.T) {
	now := time.Now()
	s := &Store{Now: func() time.Time { return now }}
	var ids []string
	for i := 0; i < MaxPending; i++ {
		p := &Pending{Plan: &extensions.Plan{}, Reviewing: true}
		id, _ := s.Add(p)
		ids = append(ids, id)
	}
	var busy *BusyError
	if _, err := s.Add(&Pending{Plan: &extensions.Plan{}}); !errors.As(err, &busy) {
		t.Fatalf("evicted a plan under review: %v", err)
	}
	now = now.Add(PlanTTL * 2)
	if err := s.With(ids[0], func(*Pending) error { return nil }); err != nil {
		t.Fatalf("plan under review expired: %v", err)
	}
}
