package extensions

import (
	"fmt"
	"strings"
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
