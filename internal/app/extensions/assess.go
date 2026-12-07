package extensions

import (
	"errors"

	ext "github.com/term-llm/term-llm/internal/extensions"
)

// Assessment is the safety picture of a plan before anything is installed:
// what to check, what the static check found, and whether the AI review is
// recommended. The CLI and the web Settings install flow share it.
type Assessment struct {
	// Files are checked in full: every file on install, and on update the
	// added and changed files plus entry points a manifest change switches on.
	Files map[string][]byte
	// Previous holds the installed text of changed files on update.
	Previous map[string][]byte
	Findings []ext.Finding
	// ReviewRecommended is true when the extension isn't official and the
	// checked files include JavaScript. The AI review defaults on then.
	ReviewRecommended bool
}

// Assess runs the static check on a plan.
func Assess(p *ext.Plan) Assessment {
	files, previous := reviewFiles(p)
	return Assessment{
		Files:             files,
		Previous:          previous,
		Findings:          ext.StaticCheckChanges(previous, files),
		ReviewRecommended: !p.Source.Official() && hasScript(files),
	}
}

// StaticRisky reports whether the static check found anything high-severity.
func (a Assessment) StaticRisky() bool {
	return ext.HighestSeverity(a.Findings) == ext.SeverityHigh
}

// ReviewInput is what the AI review of this plan sees.
func (a Assessment) ReviewInput(p *ext.Plan) ReviewInput {
	return ReviewInput{
		ID: p.ID, Manifest: p.Manifest, Source: p.Source,
		Files: a.Files, Previous: a.Previous, Findings: a.Findings, Update: p.Current != nil,
	}
}

// NewReviewer returns the model-backed AI reviewer. provider is an optional
// provider:model override; empty uses the extension-reviewer agent's
// preferences and then the default provider.
func NewReviewer(provider string) Reviewer { return modelReviewer{provider: provider} }

// ErrReviewUnavailable wraps setup failures such as no configured provider.
var ErrReviewUnavailable = errReviewUnavailable

// ReviewUnavailable reports whether a review error means no provider could be
// set up, as opposed to a review that ran and failed. Only the former falls
// back to the static check alone; a failed review needs the same approval as
// a high-severity finding, because extension code can cause it on purpose.
func ReviewUnavailable(err error) bool { return errors.Is(err, errReviewUnavailable) }
