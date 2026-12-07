package extinstall

import (
	appext "github.com/term-llm/term-llm/internal/app/extensions"
	"github.com/term-llm/term-llm/internal/extensions"
)

// FindingView is one static check finding.
type FindingView struct {
	Rule     string `json:"rule"`
	Label    string `json:"label"`
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Excerpt  string `json:"excerpt"`
}

// ChangesView lists an update's files relative to the installed copy.
type ChangesView struct {
	Added   []string `json:"added"`
	Changed []string `json:"changed"`
	Removed []string `json:"removed"`
	Dropped []string `json:"dropped"`
}

// ReviewView is the AI review's result.
type ReviewView struct {
	Model      string           `json:"model"`
	Summary    string           `json:"summary"`
	Concerns   []appext.Concern `json:"concerns"`
	Incomplete bool             `json:"incomplete"`
	Omitted    []string         `json:"omitted,omitempty"`
}

// PlanView is what the Settings review screen shows before install.
type PlanView struct {
	PlanID            string        `json:"plan_id,omitempty"`
	ID                string        `json:"id"`
	Title             string        `json:"title,omitempty"`
	Description       string        `json:"description,omitempty"`
	Source            string        `json:"source"`
	Commit            string        `json:"commit"`
	CurrentCommit     string        `json:"current_commit,omitempty"`
	Official          bool          `json:"official"`
	HasJS             bool          `json:"has_js"`
	AddsJS            bool          `json:"adds_js"`
	UpToDate          bool          `json:"up_to_date"`
	FileCount         int           `json:"file_count"`
	Size              int           `json:"size"`
	Changes           *ChangesView  `json:"changes,omitempty"`
	Findings          []FindingView `json:"findings"`
	ReviewRecommended bool          `json:"review_recommended"`
	Reviewed          bool          `json:"reviewed"`
	Review            *ReviewView   `json:"review,omitempty"`
	ReviewError       string        `json:"review_error,omitempty"`
	ReviewUnavailable bool          `json:"review_unavailable"`
	Risky             bool          `json:"risky"`
}

// UpToDateView reports an update with nothing to apply.
func UpToDateView(plan *extensions.Plan) PlanView {
	return PlanView{ID: plan.ID, Source: plan.Source.String(), Commit: plan.Commit, UpToDate: true, Findings: []FindingView{}}
}

// View renders a pending plan.
func View(planID string, p *Pending) PlanView {
	plan := p.Plan
	v := PlanView{
		PlanID: planID, ID: plan.ID, Title: plan.Manifest.Title, Description: plan.Manifest.Description,
		Source: plan.Source.String(), Commit: plan.Commit, Official: plan.Source.Official(),
		HasJS: plan.HasJS, AddsJS: plan.AddsJS(), FileCount: len(plan.Files()), Size: plan.Size(),
		Findings: findingViews(p.Check.Findings), ReviewRecommended: p.Check.ReviewRecommended,
		Reviewed: p.Reviewed, ReviewError: p.ReviewError, ReviewUnavailable: p.Unavailable, Risky: p.Risky(),
	}
	if plan.Current != nil {
		v.CurrentCommit = plan.Current.Commit
	}
	if c := plan.Changes; c != nil {
		v.Changes = &ChangesView{Added: nonNil(c.Added), Changed: nonNil(c.Changed), Removed: nonNil(c.Removed), Dropped: nonNil(c.Dropped)}
	}
	if r := p.Review; r != nil {
		v.Review = &ReviewView{Model: r.Model, Summary: r.Summary, Concerns: r.Concerns, Incomplete: r.Incomplete, Omitted: r.Omitted}
		if v.Review.Concerns == nil {
			v.Review.Concerns = []appext.Concern{}
		}
	}
	return v
}

func findingViews(findings []extensions.Finding) []FindingView {
	out := make([]FindingView, 0, len(findings))
	for _, f := range findings {
		out = append(out, FindingView{Rule: f.Rule.ID, Label: f.Rule.Label, Severity: string(f.Rule.Severity), File: f.File, Line: f.Line, Excerpt: f.Excerpt})
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
