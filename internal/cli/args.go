package cli

import (
	"fmt"
	"strings"
)

// PositionalArgs validates the positional arguments passed to a command.
type PositionalArgs func(cmd *Command, args []string) error

// NoArgs returns an error if any positional arguments are provided.
func NoArgs(cmd *Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
	}
	return nil
}

// ArbitraryArgs accepts any positional arguments.
func ArbitraryArgs(_ *Command, _ []string) error { return nil }

// ExactArgs returns an error unless there are exactly n positional arguments.
func ExactArgs(n int) PositionalArgs {
	return func(cmd *Command, args []string) error {
		if len(args) != n {
			return fmt.Errorf("accepts %d arg(s), received %d", n, len(args))
		}
		return nil
	}
}

// MinimumNArgs returns an error if there are fewer than n positional arguments.
func MinimumNArgs(n int) PositionalArgs {
	return func(cmd *Command, args []string) error {
		if len(args) < n {
			return fmt.Errorf("requires at least %d arg(s), only received %d", n, len(args))
		}
		return nil
	}
}

// MaximumNArgs returns an error if there are more than n positional arguments.
func MaximumNArgs(n int) PositionalArgs {
	return func(cmd *Command, args []string) error {
		if len(args) > n {
			return fmt.Errorf("accepts at most %d arg(s), received %d", n, len(args))
		}
		return nil
	}
}

// RangeArgs returns an error if the argument count is outside [min, max].
func RangeArgs(min, max int) PositionalArgs {
	return func(cmd *Command, args []string) error {
		if len(args) < min || len(args) > max {
			return fmt.Errorf("accepts between %d and %d arg(s), received %d", min, max, len(args))
		}
		return nil
	}
}

// OnlyValidArgs returns an error if any argument is not listed in cmd.ValidArgs.
func OnlyValidArgs(cmd *Command, args []string) error {
	if len(cmd.ValidArgs) == 0 {
		return nil
	}
	for _, arg := range args {
		if !validArgContains(cmd.ValidArgs, arg) {
			return fmt.Errorf("invalid argument %q for %q", arg, cmd.CommandPath())
		}
	}
	return nil
}

// MatchAll runs all provided PositionalArgs validators in sequence.
func MatchAll(validators ...PositionalArgs) PositionalArgs {
	return func(cmd *Command, args []string) error {
		for _, v := range validators {
			if err := v(cmd, args); err != nil {
				return err
			}
		}
		return nil
	}
}

func validArgContains(valid []string, target string) bool {
	for _, v := range valid {
		name, _, _ := strings.Cut(v, "\t")
		if name == target {
			return true
		}
	}
	return false
}

func defaultArgsCheck(cmd *Command, args []string) error {
	if !cmd.HasSubCommands() || cmd.Runnable() {
		return nil
	}
	if len(args) > 0 {
		msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
		if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
			msg += "\n\nDid you mean this?\n"
			for _, s := range suggestions {
				msg += "\t" + s + "\n"
			}
		}
		return fmt.Errorf("%s", strings.TrimRight(msg, "\n"))
	}
	return nil
}

// SuggestionsFor returns close subcommand matches for a mistyped name.
func (c *Command) SuggestionsFor(typed string) []string {
	if typed == "" {
		return nil
	}
	var suggestions []string
	for _, sub := range c.Commands() {
		if !sub.IsAvailableCommand() {
			continue
		}
		dist := levenshtein(typed, sub.Name())
		prefix := strings.HasPrefix(strings.ToLower(sub.Name()), strings.ToLower(typed))
		if dist <= 2 || prefix {
			suggestions = append(suggestions, sub.Name())
		}
	}
	return suggestions
}

func levenshtein(a, b string) int {
	a = strings.ToLower(a)
	b = strings.ToLower(b)
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, min(ins, sub))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
