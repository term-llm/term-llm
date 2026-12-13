package extensions

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	ext "github.com/term-llm/term-llm/internal/extensions"
)

// approval lists what a change needs beyond --yes. Each applies only when its
// condition holds; then --yes alone does not approve the change, and without a
// terminal the named flag must be passed as well.
type approval struct {
	// risky: the checks flagged high severity (--accept-risk).
	risky bool
	// addsJS: an update adds JavaScript to a CSS-only extension (--allow-js).
	addsJS bool
	// overwritesLocal: an update replaces files edited since install
	// (--overwrite-local).
	overwritesLocal bool
	// database: the change installs server-side SQL (--allow-db).
	database bool
}

// approve asks for action (for example "Update glow"). With every condition
// approved by its flag it behaves like confirm; otherwise it always asks, and
// fails without a terminal naming the flags still needed.
func (o Options) approve(action string, a approval) (bool, error) {
	var reasons, flags []string
	question := action
	if a.addsJS && !o.AllowJS {
		reasons = append(reasons, "it adds JavaScript")
		flags = append(flags, "--allow-js")
		question += " and allow JavaScript"
	}
	if a.database && !o.AllowDB {
		reasons = append(reasons, "it installs server-side SQL")
		flags = append(flags, "--allow-db")
		question += " and approve its server-side SQL"
	}
	if a.overwritesLocal && !o.OverwriteLocal {
		reasons = append(reasons, "it replaces files edited locally")
		flags = append(flags, "--overwrite-local")
		question += " and replace your local edits"
	}
	if a.risky && !o.AcceptRisk {
		reasons = append(reasons, "the checks flagged high-severity issues")
		flags = append(flags, "--accept-risk")
		fmt.Fprintln(o.Out, "\nThe checks flagged high-severity issues.")
		question += " anyway"
	}
	if len(flags) == 0 {
		return o.confirm(action)
	}
	noTerminal := fmt.Sprintf("confirmation required because %s; re-run with --yes %s to proceed without a terminal",
		strings.Join(reasons, " and "), strings.Join(flags, " "))
	return o.ask(question+"?", noTerminal)
}

// ApproveDatabase reviews and approves the exact server-side SQL currently
// installed for id, including SQL in a hand-made or edited extension.
func (o Options) ApproveDatabase(id string) error {
	if !o.Interactive {
		return fmt.Errorf("approve-db requires an interactive terminal")
	}
	dir, err := ResolveDir(o.Dir)
	if err != nil {
		return err
	}
	ok, err := ext.ApproveDatabase(dir, id, func(digest string, files map[string][]byte) (bool, error) {
		fmt.Fprintf(o.Out, "Server-side SQL for %s (%s):\n", id, digest)
		names := make([]string, 0, len(files))
		for name := range files {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(o.Out, "\n%s\n", name)
			for i, line := range strings.Split(string(files[name]), "\n") {
				fmt.Fprintf(o.Out, "%5d| %s\n", i+1, strconv.QuoteToGraphic(line))
			}
		}
		fmt.Fprintln(o.Out, "\nWhen enabled, this extension can run this SQL on the server. Only approve code you trust.")
		return o.ask("Approve this exact SQL?", "approve-db requires an interactive terminal")
	})
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(o.Out, "Not approved.")
		return nil
	}
	fmt.Fprintf(o.Out, "Approved the current server-side SQL for %s.\n", id)
	fmt.Fprintln(o.Out, rescanHint)
	return nil
}
