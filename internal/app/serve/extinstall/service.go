package extinstall

import (
	"context"
	"fmt"
	"slices"
	"sync"

	appext "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/extensions"
)

// Target is where installs go and what is already enabled.
type Target struct {
	Dir string
	// ConfigEnabled is serve.extensions from the main config.
	ConfigEnabled []string
	// Enabled is the enabled list in effect, including boot-flag IDs.
	Enabled []string
	// FlagControlled is true when the --extensions boot flag sets Enabled.
	FlagControlled bool
}

// Host is the serve extensions state the install flow changes.
type Host interface {
	InstallTarget() (Target, error)
	// Mutate runs fn under the extensions settings lock, then rescans, even
	// when fn fails part way.
	Mutate(fn func() error) error
	// StatusJSON is the extensions status returned after a change.
	StatusJSON() any
}

// Service is the Settings install flow. It mirrors `term-llm extensions
// install`: preview a plan (download, validate, static check), optionally run
// the AI review once, then apply. New installs start disabled.
type Service struct {
	Host  Host
	Store Store
	// Fetcher and Reviewer override GitHub and the AI review in tests.
	Fetcher   extensions.Fetcher
	Reviewer  appext.Reviewer
	slots     chan struct{}
	slotsOnce sync.Once
}

// maxConcurrentPreviews bounds previews; each can download a large archive and
// hold its files in memory.
const maxConcurrentPreviews = 2

func (s *Service) installer() (*extensions.Installer, Target, error) {
	target, err := s.Host.InstallTarget()
	if err != nil {
		return nil, target, err
	}
	fetcher := s.Fetcher
	if fetcher == nil {
		if fetcher, err = extensions.NewGitHubFetcher(); err != nil {
			return nil, target, err
		}
	}
	return &extensions.Installer{Dir: target.Dir, Fetcher: fetcher, ConfigEnabled: target.ConfigEnabled}, target, nil
}

func refuseEnabled(enabled []string, id string) error {
	if slices.Contains(enabled, id) {
		return fmt.Errorf("%s is already in the enabled list; choose another ID", id)
	}
	return nil
}

func (s *Service) remember(ctx context.Context, plan func(*extensions.Installer) (*extensions.Plan, error), install bool) (PlanView, error) {
	s.slotsOnce.Do(func() { s.slots = make(chan struct{}, maxConcurrentPreviews) })
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return PlanView{}, ctx.Err()
	}
	in, target, err := s.installer()
	if err != nil {
		return PlanView{}, err
	}
	p, err := plan(in)
	if err == nil && install {
		err = refuseEnabled(target.Enabled, p.ID)
	}
	if err != nil {
		return PlanView{}, err
	}
	if p.UpToDate {
		return UpToDateView(p), nil
	}
	pending := NewPending(p)
	id, err := s.Store.Add(pending)
	if err != nil {
		return PlanView{}, err
	}
	return View(id, pending), nil
}

// PreviewInstall plans an install from a GitHub source.
func (s *Service) PreviewInstall(ctx context.Context, source, name string) (PlanView, error) {
	return s.remember(ctx, func(in *extensions.Installer) (*extensions.Plan, error) {
		return in.PlanInstall(ctx, source, name)
	}, true)
}

// PreviewUpdate plans an update of an installed extension.
func (s *Service) PreviewUpdate(ctx context.Context, id, ref string) (PlanView, error) {
	return s.remember(ctx, func(in *extensions.Installer) (*extensions.Plan, error) {
		return in.PlanUpdate(ctx, id, ref)
	}, false)
}

// Review runs the plan's single AI review, without holding the store's lock
// while the model works.
func (s *Service) Review(ctx context.Context, planID string) (PlanView, error) {
	var input appext.ReviewInput
	err := s.Store.With(planID, func(p *Pending) error {
		if err := p.StartReview(); err != nil {
			return err
		}
		input = p.Check.ReviewInput(p.Plan)
		return nil
	})
	if err != nil {
		return PlanView{}, err
	}
	reviewer := s.Reviewer
	if reviewer == nil {
		reviewer = appext.NewReviewer("")
	}
	review, reviewErr := reviewer.Review(ctx, input)
	if reviewErr != nil && ctx.Err() != nil {
		reviewErr = ctx.Err()
	}
	var view PlanView
	err = s.Store.With(planID, func(p *Pending) error {
		p.RecordReview(review, reviewErr)
		p.Touch(s.Store.Clock())
		view = View(planID, p)
		return nil
	})
	return view, err
}

// Apply installs a reviewed plan once its approvals are given.
func (s *Service) Apply(planID string, acceptRisk, allowJS bool) error {
	var plan *extensions.Plan
	err := s.Store.With(planID, func(p *Pending) error {
		plan = p.Plan
		return p.CheckApply(acceptRisk, allowJS)
	})
	if err != nil {
		return err
	}
	return s.Host.Mutate(func() error {
		in, target, err := s.installer()
		if err != nil {
			return err
		}
		if plan.Current == nil {
			if err := refuseEnabled(target.Enabled, plan.ID); err != nil {
				return err
			}
		}
		if err := in.Apply(plan); err != nil {
			return err
		}
		s.Store.Take(planID)
		return nil
	})
}

// Discard drops a previewed plan the user cancelled.
func (s *Service) Discard(planID string) { s.Store.Take(planID) }

func (s *Service) change(id string, fn func(*extensions.Installer, Target) error) error {
	if !extensions.ValidID(id) {
		return fmt.Errorf("invalid extension ID %q", id)
	}
	return s.Host.Mutate(func() error {
		in, target, err := s.installer()
		if err != nil {
			return err
		}
		return fn(in, target)
	})
}

// Rollback restores the version an extension's last update replaced.
func (s *Service) Rollback(id string) (string, error) {
	return "", s.change(id, func(in *extensions.Installer, _ Target) error {
		_, err := in.Rollback(id)
		return err
	})
}

// Remove deletes an installed extension. It refuses only IDs a boot flag
// enables, since the flag can't be changed from Settings. The warning is set
// when serve.extensions in the main config still lists it.
func (s *Service) Remove(id string) (string, error) {
	warning := ""
	err := s.change(id, func(in *extensions.Installer, target Target) error {
		if target.FlagControlled && slices.Contains(target.Enabled, id) {
			return fmt.Errorf("the --extensions boot flag enables %s; remove it there first, then restart", id)
		}
		removed, err := in.Remove(id)
		if err == nil && removed.InConfig {
			warning = fmt.Sprintf("Removed %s, but serve.extensions in your config still lists it; remove it there.", id)
		}
		return err
	})
	return warning, err
}
