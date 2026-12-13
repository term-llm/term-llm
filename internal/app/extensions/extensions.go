package extensions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/term-llm/term-llm/internal/config"
	ext "github.com/term-llm/term-llm/internal/extensions"
	"gopkg.in/yaml.v3"
)

// Options carries the command's flags and terminal.
type Options struct {
	Dir     string
	Name    string
	Ref     string
	All     bool
	Yes     bool
	AllowJS bool
	AllowDB bool
	// Scan is ScanAuto, ScanAlways or ScanNever.
	Scan string
	// Provider overrides the AI review's provider and model (provider:model).
	Provider string
	// AcceptRisk lets --yes proceed when the checks flag high-severity issues.
	AcceptRisk bool
	// OverwriteLocal lets --yes replace files edited since install.
	OverwriteLocal bool
	In             io.Reader
	Out            io.Writer
	Interactive    bool
	// Fetcher overrides the GitHub fetcher (tests).
	Fetcher ext.Fetcher
	// Reviewer overrides the AI reviewer (tests).
	Reviewer Reviewer
}

const noTerminalMessage = "confirmation required; re-run with --yes to proceed without a terminal"

const rescanHint = "If term-llm serve web is running, select Rescan files in Settings → Extensions to load the change."

// serveConfig is the part of the main config the command reads. It never
// loads the full config, so provider credentials are not resolved.
type serveConfig struct {
	ExtensionsDir string   `yaml:"extensions_dir"`
	Extensions    []string `yaml:"extensions"`
}

// ResolveDir picks the extensions directory the same way serve does:
// --dir, then serve.extensions_dir in the main config, then
// <config dir>/extensions.
func ResolveDir(flag string) (string, error) {
	c, err := readServeConfig()
	if err != nil {
		return "", err
	}
	return resolveDir(flag, c)
}

func resolveDir(flag string, c serveConfig) (string, error) {
	dir := flag
	if dir == "" {
		dir = c.ExtensionsDir
	}
	if dir == "" {
		base, err := config.GetConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "extensions")
	}
	return filepath.Abs(dir)
}

func readServeConfig() (serveConfig, error) {
	p, err := config.FindConfigFile()
	if err != nil || p == "" {
		return serveConfig{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return serveConfig{}, fmt.Errorf("read %s: %w", p, err)
	}
	var v struct {
		Serve serveConfig `yaml:"serve"`
	}
	if err := yaml.Unmarshal(b, &v); err != nil {
		return serveConfig{}, fmt.Errorf("parse %s: %w", p, err)
	}
	return v.Serve, nil
}

func (o Options) installer() (*ext.Installer, error) {
	c, err := readServeConfig()
	if err != nil {
		return nil, err
	}
	dir, err := resolveDir(o.Dir, c)
	if err != nil {
		return nil, err
	}
	fetcher := o.Fetcher
	if fetcher == nil {
		gh, err := ext.NewGitHubFetcher()
		if err != nil {
			return nil, err
		}
		fetcher = gh
	}
	return &ext.Installer{Dir: dir, Fetcher: fetcher, ConfigEnabled: c.Extensions}, nil
}

// confirm asks a yes/no question that defaults to no. --yes answers it; without
// a terminal the command refuses rather than guessing.
func (o Options) confirm(action string) (bool, error) {
	if o.Yes {
		return true, nil
	}
	return o.ask(action+"?", noTerminalMessage)
}

// ask always prompts, even with --yes. The caller's In should be a
// *bufio.Reader so piped answers to several prompts are not lost.
func (o Options) ask(question, noTerminal string) (bool, error) {
	if !o.Interactive {
		return false, errors.New(noTerminal)
	}
	fmt.Fprintf(o.Out, "%s [y/N]: ", question)
	line, err := o.reader().ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

// Install downloads, reviews and installs one extension. It is left disabled.
func (o Options) Install(ctx context.Context, source string) error {
	in, err := o.installer()
	if err != nil {
		return err
	}
	plan, err := in.PlanInstall(ctx, source, o.Name)
	if err != nil {
		return err
	}
	o.printPlan(plan)
	if plan.HasJS {
		fmt.Fprintln(o.Out, "\nThis extension contains JavaScript. It runs in your signed-in web session and can")
		fmt.Fprintln(o.Out, "act as you, read chats and change agent files, including executable scripts. Only install code you trust.")
	}
	risky, err := o.checkSafety(ctx, plan)
	if err != nil {
		return err
	}
	fmt.Fprintln(o.Out)
	if ok, err := o.approve("Install "+plan.ID, approval{risky: risky, database: plan.Manifest.Database}); err != nil || !ok {
		if err == nil {
			fmt.Fprintln(o.Out, "Not installed.")
		}
		return err
	}
	if err := in.ApplyWithDatabaseApproval(plan); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Installed %s at %s in %s.\n", plan.ID, short(plan.Commit), filepath.Join(in.Dir, plan.ID))
	fmt.Fprintf(o.Out, "It is not enabled yet. Enable it in Settings → Extensions, or add it to %s.\n", filepath.Join(in.Dir, ext.SettingsFile))
	return nil
}

func (o Options) printPlan(p *ext.Plan) {
	w := tabwriter.NewWriter(o.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "%s (%s)\n", clean(p.Manifest.Title), p.ID)
	if p.Manifest.Description != "" {
		fmt.Fprintf(w, "  %s\n", clean(p.Manifest.Description))
	}
	fmt.Fprintf(w, "\nSource:\t%s\n", displaySource(p.Source))
	if p.Official {
		fmt.Fprintln(w, "Publisher:\tterm-llm (official)")
	} else if p.OfficialUnverified != "" {
		fmt.Fprintf(w, "Publisher:\tunverified; %s\n", clean(p.OfficialUnverified))
	}
	fmt.Fprintf(w, "Commit:\t%s (%s)\n", short(p.Commit), refLabel(p.Source.Ref))
	fmt.Fprintf(w, "Contains:\t%s\n", kindLabel(p.HasJS))
	fmt.Fprintf(w, "Files:\t%d (%s)\n", len(p.Files()), humanBytes(p.Size()))
	_ = w.Flush()
}

// Update updates the named extensions, or every installed one with --all.
func (o Options) Update(ctx context.Context, ids []string) error {
	in, err := o.installer()
	if err != nil {
		return err
	}
	if o.All {
		if len(ids) > 0 {
			return errors.New("pass extension IDs or --all, not both")
		}
		if o.Ref != "" {
			return errors.New("--ref applies to one extension at a time")
		}
		lock, err := in.Records()
		if err != nil {
			return err
		}
		for id := range lock {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			fmt.Fprintln(o.Out, "No installed extensions to update.")
			return nil
		}
		sort.Strings(ids)
	}
	if len(ids) == 0 {
		return errors.New("name an extension to update, or pass --all")
	}
	if o.Ref != "" && len(ids) > 1 {
		return errors.New("--ref applies to one extension at a time")
	}
	updated := false
	var failures []string
	for _, id := range ids {
		changed, err := o.updateOne(ctx, in, id)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", id, err))
			fmt.Fprintf(o.Out, "%s: %v\n", id, err)
			continue
		}
		updated = updated || changed
	}
	if updated {
		fmt.Fprintln(o.Out, rescanHint)
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d of %d updates failed", len(failures), len(ids))
	}
	return nil
}

func (o Options) updateOne(ctx context.Context, in *ext.Installer, id string) (bool, error) {
	plan, err := in.PlanUpdate(ctx, id, o.Ref)
	if err != nil {
		return false, err
	}
	if plan.UpToDate {
		fmt.Fprintf(o.Out, "%s is up to date at %s (%s).\n", id, short(plan.Commit), refLabel(plan.Source.Ref))
		return false, nil
	}
	fmt.Fprintf(o.Out, "%s: %s → %s (%s)\n", id, short(plan.Current.Commit), short(plan.Commit), refLabel(plan.Source.Ref))
	printChanges(o.Out, plan.Changes)
	if plan.OfficialUnverified != "" {
		fmt.Fprintf(o.Out, "  Not treated as official: %s.\n", clean(plan.OfficialUnverified))
	}
	if plan.AddsJS() {
		fmt.Fprintln(o.Out, "  This update adds JavaScript to a CSS-only extension. JavaScript runs in your signed-in")
		fmt.Fprintln(o.Out, "  web session and can act as you, read chats and change agent files, including executable scripts.")
	}
	risky, err := o.checkSafety(ctx, plan)
	if err != nil {
		return false, err
	}
	fmt.Fprintln(o.Out)
	gate := approval{risky: risky, addsJS: plan.AddsJS(), overwritesLocal: plan.OverwritesLocalEdits(), database: plan.Manifest.Database}
	if ok, err := o.approve("Update "+id, gate); err != nil || !ok {
		if err == nil {
			fmt.Fprintf(o.Out, "Skipped %s.\n", id)
		}
		return false, err
	}
	if err := in.ApplyWithDatabaseApproval(plan); err != nil {
		return false, err
	}
	fmt.Fprintf(o.Out, "Updated %s. Restore the previous files with `term-llm extensions rollback %s`.\n", id, id)
	return true, nil
}

func printChanges(out io.Writer, c *ext.Changes) {
	if c == nil {
		return
	}
	for _, group := range []struct {
		mark  string
		files []string
	}{{"+", c.Added}, {"~", c.Changed}, {"-", c.Removed}} {
		for _, f := range group.files {
			fmt.Fprintf(out, "  %s %s\n", group.mark, clean(f))
		}
	}
	if len(c.Added)+len(c.Changed)+len(c.Removed) == 0 {
		fmt.Fprintln(out, "  (no file changes)")
	}
	if len(c.Edited) > 0 {
		fmt.Fprintln(out, "  These files were edited locally since install. The update replaces them; the edited copy is kept for one rollback:")
		printList(out, c.Edited)
	}
	if c.EditedUnknown {
		fmt.Fprintln(out, "  Files were edited locally since install (this install predates per-file records, so they can't be listed).")
		fmt.Fprintln(out, "  The update replaces them; the edited copy is kept for one rollback.")
	}
	if len(c.Dropped) > 0 {
		fmt.Fprintln(out, "  Local files that are not part of the extension will be moved to the rollback copy and not carried over:")
		printList(out, c.Dropped)
	}
}

func printList(out io.Writer, names []string) {
	for i, f := range names {
		if i == 20 {
			fmt.Fprintf(out, "    ... and %d more\n", len(names)-i)
			break
		}
		fmt.Fprintf(out, "    %s\n", clean(f))
	}
}

// Rollback restores the version an extension's last update replaced.
func (o Options) Rollback(id string) error {
	in, err := o.installer()
	if err != nil {
		return err
	}
	restored, err := in.Rollback(id)
	if err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Rolled %s back to %s. Run rollback again to return to %s.\n", id, short(restored.Commit), short(restored.Previous.Commit))
	if restored.Files["database/queries.sql"] != "" || restored.Previous.Files["database/queries.sql"] != "" {
		fmt.Fprintln(o.Out, "Rollback restores files, not database contents. Older code may refuse a newer schema; use matching code or restore a matching backup offline.")
	}
	fmt.Fprintln(o.Out, rescanHint)
	return nil
}

// Remove deletes an installed extension after confirmation.
func (o Options) Remove(id string) error {
	in, err := o.installer()
	if err != nil {
		return err
	}
	if ok, err := o.confirm("Remove " + id + " and its rollback copy"); err != nil || !ok {
		if err == nil {
			fmt.Fprintln(o.Out, "Not removed.")
		}
		return err
	}
	removed, err := in.Remove(id)
	if err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Removed %s.\n", id)
	if removed.WasEnabled {
		fmt.Fprintf(o.Out, "It was enabled, so it was also removed from %s.\n", ext.SettingsFile)
		fmt.Fprintln(o.Out, rescanHint)
	}
	if removed.InConfig {
		fmt.Fprintf(o.Out, "serve.extensions in your config still lists %s; remove it there, or serve will report it as missing.\n", id)
	}
	return nil
}

// List prints every extension in the directory with its source.
func (o Options) List() error {
	in, err := o.installer()
	if err != nil {
		return err
	}
	items, enabledKnown, err := in.List()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Fprintf(o.Out, "No extensions in %s.\n", in.Dir)
		fmt.Fprintln(o.Out, "Install one with `term-llm extensions install owner/repo`.")
		return nil
	}
	w := tabwriter.NewWriter(o.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTITLE\tSTATUS\tCONTAINS\tSOURCE")
	for _, item := range items {
		status := "disabled"
		if item.Enabled {
			status = "enabled"
		}
		if item.Error != "" {
			status = "error"
		}
		source := "local"
		if item.Installed != nil {
			source = fmt.Sprintf("%s @ %s", displaySource(item.Installed.Source), short(item.Installed.Commit))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", item.ID, clean(item.Title), status, kindLabel(item.JS != ""), source)
	}
	_ = w.Flush()
	for _, item := range items {
		if item.Error != "" {
			fmt.Fprintf(o.Out, "%s: %s\n", item.ID, clean(item.Error))
		}
	}
	if !enabledKnown {
		fmt.Fprintln(o.Out, "\nNo enabled list in extensions.yaml or serve.extensions; extensions enabled only through serve --extensions show as disabled here.")
	}
	return nil
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

func refLabel(ref string) string {
	if ref == "" {
		return "default branch"
	}
	return short40(ref)
}

// short40 abbreviates a full commit SHA and leaves branch and tag names alone.
func short40(ref string) string {
	if len(ref) == 40 && strings.Trim(ref, "0123456789abcdef") == "" {
		return ref[:7]
	}
	return ref
}

func displaySource(s ext.Source) string {
	s.Ref = short40(s.Ref)
	return s.String()
}

func kindLabel(js bool) string {
	if js {
		return "JavaScript"
	}
	return "CSS only"
}

func humanBytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// clean strips control and bidirectional-override characters from text that
// came from an extension's repository, so it cannot redraw the review the
// user is approving.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s)
}
