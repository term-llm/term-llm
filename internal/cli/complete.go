package cli

import (
	"fmt"
	"strings"
)

const (
	// ShellCompRequestCmd requests shell completions with optional descriptions.
	ShellCompRequestCmd = "__complete"
	// ShellCompNoDescRequestCmd requests shell completions without descriptions.
	ShellCompNoDescRequestCmd = "__completeNoDesc"
)

// ShellCompDirective is a bitmask controlling how the shell presents completions.
type ShellCompDirective int

const (
	ShellCompDirectiveError ShellCompDirective = 1 << iota
	ShellCompDirectiveNoSpace
	ShellCompDirectiveNoFileComp
	ShellCompDirectiveFilterFileExt
	ShellCompDirectiveFilterDirs
	ShellCompDirectiveKeepOrder

	ShellCompDirectiveDefault ShellCompDirective = 0
)

// String returns a human-readable description of the directive bitmask.
func (d ShellCompDirective) String() string {
	if d == ShellCompDirectiveDefault {
		return "ShellCompDirectiveDefault"
	}
	var names []string
	if d&ShellCompDirectiveError != 0 {
		names = append(names, "ShellCompDirectiveError")
	}
	if d&ShellCompDirectiveNoSpace != 0 {
		names = append(names, "ShellCompDirectiveNoSpace")
	}
	if d&ShellCompDirectiveNoFileComp != 0 {
		names = append(names, "ShellCompDirectiveNoFileComp")
	}
	if d&ShellCompDirectiveFilterFileExt != 0 {
		names = append(names, "ShellCompDirectiveFilterFileExt")
	}
	if d&ShellCompDirectiveFilterDirs != 0 {
		names = append(names, "ShellCompDirectiveFilterDirs")
	}
	if d&ShellCompDirectiveKeepOrder != 0 {
		names = append(names, "ShellCompDirectiveKeepOrder")
	}
	return strings.Join(names, ", ")
}

// Completion represents a completion candidate, optionally with a TAB-delimited description.
type Completion = string

// CompletionFunc generates dynamic completion candidates for a command or flag.
type CompletionFunc = func(cmd *Command, args []string, toComplete string) ([]Completion, ShellCompDirective)

// CompletionWithDesc formats a completion choice with an optional description.
func CompletionWithDesc(choice, description string) Completion {
	if description == "" {
		return choice
	}
	return choice + "\t" + description
}

// NoFileCompletions disables fallback file completion without emitting candidates.
func NoFileCompletions(_ *Command, _ []string, _ string) ([]Completion, ShellCompDirective) {
	return nil, ShellCompDirectiveNoFileComp
}

func isCompRequest(arg string) bool {
	return arg == ShellCompRequestCmd || arg == ShellCompNoDescRequestCmd
}

func (c *Command) executeCompletion(requestCmd string, args []string) error {
	noDesc := requestCmd == ShellCompNoDescRequestCmd
	_, completions, directive, err := c.getCompletions(args)
	if err != nil {
		_, _ = fmt.Fprintf(c.ErrOrStderr(), "Completion error: %v\n", err)
		completions = nil
		directive = ShellCompDirectiveError
	}

	out := c.OutOrStdout()
	for _, comp := range completions {
		comp, _, _ = strings.Cut(comp, "\n")
		if noDesc {
			comp, _, _ = strings.Cut(comp, "\t")
		}
		comp = strings.TrimSpace(comp)
		_, _ = fmt.Fprintln(out, comp)
	}
	_, _ = fmt.Fprintf(out, ":%d\n", directive)
	_, _ = fmt.Fprintf(c.ErrOrStderr(), "Completion ended with directive: %s\n", directive.String())
	return nil
}

func (c *Command) getCompletions(args []string) (*Command, []Completion, ShellCompDirective, error) {
	if len(args) == 0 {
		args = []string{""}
	}
	toComplete := args[len(args)-1]
	trimmedArgs := args[:len(args)-1]

	root := c.Root()
	// Support built-in "help [cmd...]" completion cleanly.
	if helpArgs, ok := root.matchBuiltinHelp(trimmedArgs); ok {
		return completeBuiltinHelp(root, helpArgs, toComplete)
	}

	finalCmd, finalArgs, err := root.Find(trimmedArgs)
	if err != nil {
		return c, nil, ShellCompDirectiveDefault, fmt.Errorf("unable to find a command for arguments: %v", trimmedArgs)
	}
	finalCmd.ctx = c.ctx

	if !finalCmd.DisableFlagParsing {
		finalCmd.InitDefaultHelpFlag()
		finalCmd.InitDefaultVersionFlag()
		finalCmd.mergePersistentFlags()
		// Snapshot and restore flags so completion never mutates live command state.
		restore := finalCmd.Flags().snapshot()
		defer restore()
		finalCmd.resetAutoFlags()
	}

	scan := scanCompletionArgs(finalCmd, finalArgs, toComplete)
	if scan.flagErr != nil && !scan.terminated {
		return finalCmd, nil, ShellCompDirectiveDefault, scan.flagErr
	}

	if err := finalCmd.ParseFlags(scan.parseArgs); err != nil {
		return finalCmd, nil, ShellCompDirectiveDefault, fmt.Errorf("error while parsing flags from args %v: %w", scan.parseArgs, err)
	}

	if autoHelpOrVersionSet(finalCmd) {
		return finalCmd, nil, ShellCompDirectiveNoFileComp, nil
	}

	posArgs := scan.parseArgs
	if !finalCmd.DisableFlagParsing {
		posArgs = finalCmd.Flags().Args()
	}

	if scan.flag != nil && !scan.terminated {
		return completeFlagValue(finalCmd, scan.flag, posArgs, scan.toComplete)
	}

	if scan.flag == nil && len(toComplete) > 0 && toComplete[0] == '-' && !strings.Contains(toComplete, "=") && !scan.terminated {
		comps, dir := completeFlagNames(finalCmd, toComplete)
		if !finalCmd.DisableFlagParsing {
			return finalCmd, comps, dir, nil
		}
		if finalCmd.ValidArgsFunction != nil {
			extra, extraDir := finalCmd.ValidArgsFunction(finalCmd, posArgs, toComplete)
			comps = append(comps, extra...)
			dir = extraDir
		}
		return finalCmd, comps, dir, nil
	}

	return completeCommandOrArgs(finalCmd, posArgs, toComplete)
}

func completeBuiltinHelp(root *Command, helpArgs []string, toComplete string) (*Command, []Completion, ShellCompDirective, error) {
	target, _, err := root.Find(helpArgs)
	if err != nil {
		return root, nil, ShellCompDirectiveNoFileComp, nil
	}
	var comps []Completion
	for _, sub := range target.Commands() {
		if sub.IsAvailableCommand() && strings.HasPrefix(sub.Name(), toComplete) {
			comps = append(comps, CompletionWithDesc(sub.Name(), sub.Short))
		}
	}
	return target, comps, ShellCompDirectiveNoFileComp, nil
}

func completeFlagValue(cmd *Command, flag *Flag, posArgs []string, toComplete string) (*Command, []Completion, ShellCompDirective, error) {
	if len(flag.FilenameExts) > 0 {
		return cmd, append([]Completion(nil), flag.FilenameExts...), ShellCompDirectiveFilterFileExt, nil
	}
	if flag.DirOnly {
		return cmd, nil, ShellCompDirectiveFilterDirs, nil
	}
	if flag.CompletionFunc != nil {
		comps, dir := flag.CompletionFunc(cmd, posArgs, toComplete)
		return cmd, comps, dir, nil
	}
	return cmd, nil, ShellCompDirectiveDefault, nil
}

func completeFlagNames(cmd *Command, toComplete string) ([]Completion, ShellCompDirective) {
	excluded := mutuallyExclusiveBlocked(cmd)
	comps := completeRequiredFlags(cmd, toComplete, excluded)
	if len(comps) == 0 {
		add := func(fs *FlagSet, f *Flag) {
			if f.Hidden || f.Deprecated != "" || excluded[f.Name] {
				return
			}
			if f.Changed && !isRepeatableValue(f.Value) {
				return
			}
			comps = append(comps, flagNameCandidates(fs, f, toComplete)...)
		}
		inherited := cmd.InheritedFlags()
		inherited.VisitAll(func(f *Flag) { add(inherited, f) })
		local := cmd.LocalFlags()
		local.VisitAll(func(f *Flag) { add(local, f) })
	}
	return comps, ShellCompDirectiveNoFileComp
}

func completeCommandOrArgs(cmd *Command, posArgs []string, toComplete string) (*Command, []Completion, ShellCompDirective, error) {
	var comps []Completion
	directive := ShellCompDirectiveDefault

	hasLocalFlag := hasLocalNonPersistentFlagChanged(cmd)
	if len(posArgs) == 0 && !hasLocalFlag {
		for _, sub := range cmd.Commands() {
			if !sub.IsAvailableCommand() {
				continue
			}
			directive = ShellCompDirectiveNoFileComp
			if strings.HasPrefix(sub.Name(), toComplete) {
				comps = append(comps, CompletionWithDesc(sub.Name(), sub.Short))
			}
		}
		if cmd == cmd.Root() && cmd.HasAvailableSubCommands() && cmd.findChild("help") == nil && strings.HasPrefix("help", toComplete) {
			comps = append(comps, CompletionWithDesc("help", "Help about any command"))
		}
	}

	excluded := mutuallyExclusiveBlocked(cmd)
	comps = append(comps, completeRequiredFlags(cmd, toComplete, excluded)...)

	if len(cmd.ValidArgs) > 0 {
		if len(posArgs) == 0 {
			for _, v := range cmd.ValidArgs {
				if strings.HasPrefix(v, toComplete) {
					comps = append(comps, v)
				}
			}
			directive = ShellCompDirectiveNoFileComp
		}
		return cmd, comps, directive, nil
	}

	if cmd.ValidArgsFunction != nil {
		extra, dir := cmd.ValidArgsFunction(cmd, posArgs, toComplete)
		comps = append(comps, extra...)
		directive = dir
	}
	return cmd, comps, directive, nil
}

func completeRequiredFlags(cmd *Command, toComplete string, excluded map[string]bool) []Completion {
	var comps []Completion
	flags := cmd.Flags()
	flags.VisitAll(func(f *Flag) {
		if !f.Required || f.Changed || f.Hidden || f.Deprecated != "" || excluded[f.Name] {
			return
		}
		comps = append(comps, flagNameCandidates(flags, f, toComplete)...)
	})
	return comps
}

func flagNameCandidates(fs *FlagSet, f *Flag, toComplete string) []Completion {
	var out []Completion
	longName := "--" + f.Name
	if strings.HasPrefix(longName, toComplete) {
		out = append(out, CompletionWithDesc(longName, f.Usage))
	}
	if f.Shorthand != "" && fs.ShorthandLookup(f.Shorthand) == f && (toComplete == "-" || toComplete == "-"+f.Shorthand) {
		out = append(out, CompletionWithDesc("-"+f.Shorthand, f.Usage))
	}
	return out
}

func mutuallyExclusiveBlocked(cmd *Command) map[string]bool {
	blocked := map[string]bool{}
	for cur := cmd; cur != nil; cur = cur.parent {
		for _, group := range cur.mutuallyExclusive {
			anySet := false
			for _, name := range group {
				if cmd.Flags().Changed(name) {
					anySet = true
					break
				}
			}
			if !anySet {
				continue
			}
			for _, name := range group {
				if !cmd.Flags().Changed(name) {
					blocked[name] = true
				}
			}
		}
	}
	return blocked
}

func hasLocalNonPersistentFlagChanged(cmd *Command) bool {
	changed := false
	cmd.LocalNonPersistentFlags().VisitAll(func(f *Flag) {
		if f.Changed {
			changed = true
		}
	})
	return changed
}

func autoHelpOrVersionSet(cmd *Command) bool {
	for _, name := range []string{"help", "version"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.autoGenerated && f.Changed {
			return true
		}
	}
	return false
}

type compArgScan struct {
	flag       *Flag
	parseArgs  []string
	toComplete string
	terminated bool
	flagErr    error
}

// scanCompletionArgs walks preceding argv tokens using the exact parser token
// consumption rules so attached short values (-popenai), negative flag values
// (--max-turns -1), and pending required values (--provider -) are classified
// accurately without guessing from only the final token.
func scanCompletionArgs(cmd *Command, args []string, lastArg string) compArgScan {
	if cmd.DisableFlagParsing {
		return compArgScan{parseArgs: args, toComplete: lastArg}
	}
	flags := cmd.Flags()
	interspersed := flags.Interspersed()

	var pending *Flag
	pendingIdx := -1
	terminated := false

	for i := 0; i < len(args); i++ {
		if terminated {
			break
		}
		tok := args[i]
		if pending != nil {
			// This token satisfies the preceding flag's value, even if it starts with "-".
			pending = nil
			pendingIdx = -1
			continue
		}
		if tok == "--" {
			terminated = true
			continue
		}
		if len(tok) <= 1 || tok[0] != '-' {
			if !interspersed {
				terminated = true
			}
			continue
		}
		if strings.HasPrefix(tok, "--") {
			if strings.Contains(tok, "=") {
				continue
			}
			f := flags.Lookup(tok[2:])
			if f == nil {
				// Let ParseFlags surface the error unless flags were terminated later.
				continue
			}
			if f.NoOptDefVal == "" {
				pending = f
				pendingIdx = i
			}
			continue
		}
		if p, ok := scanShortTokenPending(flags, tok[1:]); ok {
			pending = p
			pendingIdx = i
		}
	}

	if terminated {
		return compArgScan{parseArgs: args, toComplete: lastArg, terminated: true}
	}

	// Preceding flag requires a value: lastArg is that value even if it starts with "-".
	if pending != nil {
		return compArgScan{
			flag:       pending,
			parseArgs:  removeAt(args, pendingIdx),
			toComplete: lastArg,
		}
	}

	// Inline --flag=val or -f=val on the token being completed.
	if len(lastArg) > 0 && lastArg[0] == '-' {
		if eq := strings.IndexByte(lastArg, '='); eq >= 0 {
			flag, flagName := resolveInlineCompletionFlag(flags, lastArg[:eq])
			if flag == nil {
				return compArgScan{
					parseArgs:  args,
					toComplete: lastArg,
					flagErr:    fmt.Errorf("subcommand %q does not support flag %q", cmd.Name(), flagName),
				}
			}
			return compArgScan{
				flag:       flag,
				parseArgs:  args,
				toComplete: lastArg[eq+1:],
			}
		}
	}

	return compArgScan{parseArgs: args, toComplete: lastArg}
}

func scanShortTokenPending(flags *FlagSet, shorthands string) (*Flag, bool) {
	if strings.HasPrefix(shorthands, "test.") {
		return nil, false
	}
	for len(shorthands) > 0 {
		ch := shorthands[0]
		rest := shorthands[1:]
		f := flags.ShorthandLookup(string(ch))
		if f == nil {
			return nil, false
		}
		if len(rest) > 0 && rest[0] == '=' {
			return nil, false
		}
		if f.NoOptDefVal != "" {
			shorthands = rest
			continue
		}
		if len(rest) > 0 {
			// Remaining bytes are the attached value (e.g. -popenai).
			return nil, false
		}
		return f, true
	}
	return nil, false
}

func resolveInlineCompletionFlag(flags *FlagSet, prefix string) (*Flag, string) {
	if strings.HasPrefix(prefix, "--") {
		name := prefix[2:]
		return flags.Lookup(name), name
	}
	if len(prefix) < 2 {
		return nil, ""
	}
	shorthands := prefix[1:]
	for len(shorthands) > 1 {
		f := flags.ShorthandLookup(string(shorthands[0]))
		if f == nil || f.NoOptDefVal == "" {
			// Earlier non-bool short flag consumed the rest including '=' as an attached value.
			return nil, string(shorthands[0])
		}
		shorthands = shorthands[1:]
	}
	name := shorthands
	return flags.ShorthandLookup(name), name
}
