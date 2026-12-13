package extensions

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	ext "github.com/term-llm/term-llm/internal/extensions"
)

// Scan modes for the AI review. The static check always runs.
const (
	// ScanAuto asks before reviewing extensions that aren't official and
	// contain JavaScript, defaulting to yes. Without a terminal or with --yes it
	// reviews without asking.
	ScanAuto = ""
	// ScanAlways reviews every install and update, official or not.
	ScanAlways = "always"
	// ScanNever skips the AI review.
	ScanNever = "never"
)

// checkSafety runs the static check and, when wanted, the AI review, prints
// both, and reports whether anything high-severity came up.
func (o Options) checkSafety(ctx context.Context, p *ext.Plan) (bool, error) {
	// Fail before sending code to a provider when the result can't be
	// confirmed anyway.
	if !o.Interactive && !o.Yes {
		return false, errors.New(noTerminalMessage)
	}
	if p.Manifest.Database {
		fmt.Fprintln(o.Out, "\nThis extension contains SQL that runs on the server when enabled.")
		fmt.Fprintln(o.Out, "Review the queries and migrations before approving them.")
	}
	files, previous := reviewFiles(p)
	findings := ext.StaticCheckChanges(previous, files)
	o.printFindings(findings, p.Current != nil)
	risky := ext.HighestSeverity(findings) == ext.SeverityHigh

	want, err := o.wantReview(p, files)
	if err != nil || !want {
		if err == nil && len(files) == 0 && o.Scan != ScanNever && (o.Scan == ScanAlways || o.Provider != "") {
			fmt.Fprintln(o.Out, "AI review: nothing to review; the update only removes files.")
		}
		return risky, err
	}
	reviewer := o.Reviewer
	if reviewer == nil {
		reviewer = modelReviewer{provider: o.Provider}
	}
	fmt.Fprintf(o.Out, "\nReviewing with the %s agent...\n", ReviewerAgent)
	review, err := reviewer.Review(ctx, ReviewInput{
		ID: p.ID, Manifest: p.Manifest, Source: p.Source,
		Files: files, Previous: previous, Findings: findings, Update: p.Current != nil,
	})
	switch {
	case errors.Is(err, errDatabaseNotReviewed):
		return false, err
	case errors.Is(err, errReviewUnavailable) && (o.Scan == ScanAlways || o.Provider != ""):
		// The user asked for this review; don't quietly go on without it.
		return false, fmt.Errorf("%w; fix it, or pass --no-scan to rely on the static check", err)
	case errors.Is(err, errReviewUnavailable):
		// No provider: the static check is all there is, as documented.
		fmt.Fprintf(o.Out, "AI review skipped: %s\n", clean(err.Error()))
		fmt.Fprintln(o.Out, "Only the static check ran. Configure a provider, or pass --provider, to review the code.")
		return risky, nil
	case err != nil:
		// The review ran and failed. Extension code can cause that on purpose,
		// so it needs the same explicit approval as a high-severity finding.
		fmt.Fprintf(o.Out, "AI review failed: %s\n", clean(err.Error()))
		return true, nil
	}
	o.printReview(review)
	// Code the review did not see could hold anything, so an incomplete review
	// needs the same explicit approval as a high-severity finding.
	return risky || review.Risky() || review.Incomplete, nil
}

// reviewFiles picks what to check: every file on install, and on update the
// added and changed files with the installed text of changed files. When the
// manifest changes, its entry points are checked in full and without their
// installed text, since an update can switch on a file that was already
// shipped but never loaded; a diff of it would hide what now runs. The server
// approves an entire SQL program, so a review always sees the complete program.
func reviewFiles(p *ext.Plan) (map[string][]byte, map[string][]byte) {
	all := p.Contents()
	if p.Current == nil || p.Changes == nil {
		return all, nil
	}
	files := map[string][]byte{}
	manifestChanged := p.AddsJS()
	for _, name := range append(append([]string{}, p.Changes.Added...), p.Changes.Changed...) {
		if b, ok := all[name]; ok {
			files[name] = b
		}
		manifestChanged = manifestChanged || name == "extension.yaml"
	}
	for name, b := range all {
		if fileKind(name) == "sql" {
			files[name] = b
		}
	}
	if manifestChanged {
		for _, entry := range []string{p.Manifest.JS, p.Manifest.CSS, p.Manifest.Icons} {
			if b, ok := all[entry]; ok && entry != "" {
				files[entry] = b
			}
		}
	}
	previous := map[string][]byte{}
	for name, b := range p.PreviousContents() {
		if _, ok := files[name]; ok {
			previous[name] = b
		}
	}
	if manifestChanged {
		for _, entry := range []string{p.Manifest.JS, p.Manifest.CSS, p.Manifest.Icons} {
			delete(previous, entry)
		}
	}
	return files, previous
}

// wantReview decides whether to run the AI review, asking when the mode is
// automatic and the extension has JavaScript or SQL to review and is not official.
// Choosing a provider asks for the review like --scan.
func (o Options) wantReview(p *ext.Plan, files map[string][]byte) (bool, error) {
	switch {
	case o.Scan == ScanNever:
		return false, nil
	case o.Scan == ScanAlways, o.Provider != "":
		return len(files) > 0, nil
	}
	if p.Official || !hasExecutableFiles(files) {
		return false, nil
	}
	if o.Yes || !o.Interactive {
		return true, nil
	}
	what := "This extension contains JavaScript. Scan it before installing?"
	switch {
	case p.Manifest.Database:
		what = "This extension contains server-side SQL. Run the AI review before proceeding?"
	case p.Current != nil:
		what = "This update changes JavaScript. Scan the changes before updating?"
	}
	return o.askDefaultYes(what)
}

func hasExecutableFiles(files map[string][]byte) bool {
	for name := range files {
		if kind := fileKind(name); kind == "script" || kind == "sql" {
			return true
		}
	}
	return false
}

// askDefaultYes asks a question whose empty answer is yes.
func (o Options) askDefaultYes(question string) (bool, error) {
	fmt.Fprintf(o.Out, "\n%s [Y/n]: ", question)
	line, err := o.reader().ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes", nil
}

func (o Options) reader() *bufio.Reader {
	if r, ok := o.In.(*bufio.Reader); ok {
		return r
	}
	return bufio.NewReader(o.In)
}

// printFindings shows static check results grouped by rule, a few locations each.
func (o Options) printFindings(findings []ext.Finding, update bool) {
	scope := ""
	if update {
		scope = " on the changed lines"
	}
	if len(findings) == 0 {
		fmt.Fprintf(o.Out, "\nStatic check: nothing flagged%s.\n", scope)
		return
	}
	fmt.Fprintf(o.Out, "\nStatic check%s (patterns only; the code was not run):\n", scope)
	var order []*ext.Rule
	byRule := map[*ext.Rule][]ext.Finding{}
	for _, f := range findings {
		if byRule[f.Rule] == nil {
			order = append(order, f.Rule)
		}
		byRule[f.Rule] = append(byRule[f.Rule], f)
	}
	for _, r := range order {
		group := byRule[r]
		fmt.Fprintf(o.Out, "  %-6s  %s\n", r.Severity, r.Label)
		for i, f := range group {
			if i == 3 {
				fmt.Fprintf(o.Out, "          ... and %d more\n", len(group)-i)
				break
			}
			fmt.Fprintf(o.Out, "          %s:%d  %s\n", clean(f.File), f.Line, clean(f.Excerpt))
		}
	}
}

func (o Options) printReview(r *Review) {
	fmt.Fprintf(o.Out, "\nAI review (%s):\n", clean(r.Model))
	if s := strings.TrimSpace(r.Summary); s != "" {
		fmt.Fprintf(o.Out, "  %s\n", clean(s))
	}
	if len(r.Concerns) == 0 {
		fmt.Fprintln(o.Out, "  No concerns raised.")
	}
	for _, c := range r.Concerns {
		where := clean(c.File)
		if c.Line > 0 {
			where = fmt.Sprintf("%s:%d", where, c.Line)
		}
		fmt.Fprintf(o.Out, "  %-6s  %s  %s\n", c.Severity, where, clean(c.What))
	}
	if len(r.Omitted) > 0 {
		fmt.Fprintf(o.Out, "  Not reviewed (size limit): %s\n", clean(strings.Join(r.Omitted, ", ")))
	}
	if r.Incomplete {
		fmt.Fprintln(o.Out, "  The review is incomplete, so it counts as high severity; read the code yourself before trusting it.")
	}
	fmt.Fprintln(o.Out, "  An AI review can miss things, so only install code you trust.")
}
