package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
)

// Group organizes subcommands under a titled section in help output.
type Group struct {
	ID    string
	Title string
}

// Command defines a CLI command or subcommand, its flags, validation, and handler.
//
// A Command tree holds mutable parsed flag state and cached flag-inheritance
// views, so a single Command tree must not be executed or mutated concurrently
// across goroutines. Use CloneDetached to parse arguments against a detached
// copy of a command's FlagSets.
type Command struct {
	Use     string
	Aliases []string
	Short   string
	Long    string
	Example string
	Version string
	GroupID string

	Hidden             bool
	DisableFlagParsing bool
	SilenceErrors      bool
	SilenceUsage       bool

	// Inheritable startup traits evaluated from leaf up to root.
	IsolatedStartup bool
	SkipProfiling   bool

	ValidArgs         []string
	ValidArgsFunction CompletionFunc
	Args              PositionalArgs
	Annotations       map[string]string

	PersistentPreRunE  func(cmd *Command, args []string) error
	PersistentPostRunE func(cmd *Command, args []string) error
	Run                func(cmd *Command, args []string)
	RunE               func(cmd *Command, args []string) error

	parent            *Command
	commands          []*Command
	groups            []*Group
	flags             *FlagSet
	pflags            *FlagSet
	parentsPflags     *FlagSet
	args              []string
	ctx               context.Context
	in                io.Reader
	out               io.Writer
	err               io.Writer
	helpFunc          func(*Command, []string)
	mutuallyExclusive [][]string
	preExecuteHook    func(target *Command)
}

// Name returns the command's canonical name (the first word of Use).
func (c *Command) Name() string {
	fields := strings.Fields(c.Use)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// CommandPath returns the full space-separated command path from the root.
func (c *Command) CommandPath() string {
	if c.parent != nil {
		return c.parent.CommandPath() + " " + c.Name()
	}
	return c.Name()
}

// UseLine returns the full usage line for the command.
func (c *Command) UseLine() string {
	var useline string
	if c.parent != nil {
		useline = c.parent.CommandPath() + " " + c.Use
	} else {
		useline = c.Use
	}
	if !c.DisableFlagParsing && c.hasAnyAvailableFlags() && !strings.Contains(useline, "[flags]") {
		useline += " [flags]"
	}
	return useline
}

// Parent returns the command's parent, or nil for the root command.
func (c *Command) Parent() *Command { return c.parent }

// Root returns the root ancestor of the command tree.
func (c *Command) Root() *Command {
	cur := c
	for cur.parent != nil {
		cur = cur.parent
	}
	return cur
}

// AddCommand registers one or more child subcommands on c.
func (c *Command) AddCommand(cmds ...*Command) {
	for _, sub := range cmds {
		if sub == nil || sub == c {
			continue
		}
		sub.parent = c
		c.commands = append(c.commands, sub)
	}
}

// AddGroup registers one or more help groups for child subcommands on c.
func (c *Command) AddGroup(groups ...*Group) {
	for _, g := range groups {
		if g == nil || g.ID == "" {
			continue
		}
		replaced := false
		for i, existing := range c.groups {
			if existing.ID == g.ID {
				c.groups[i] = g
				replaced = true
				break
			}
		}
		if !replaced {
			c.groups = append(c.groups, g)
		}
	}
}

// Groups returns the registered help groups in registration order.
func (c *Command) Groups() []*Group {
	if len(c.groups) == 0 {
		return nil
	}
	return append([]*Group(nil), c.groups...)
}

// Commands returns the child subcommands sorted alphabetically by name.
func (c *Command) Commands() []*Command {
	if len(c.commands) == 0 {
		return nil
	}
	sorted := append([]*Command(nil), c.commands...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name() < sorted[j].Name() })
	return sorted
}

// Runnable reports whether the command has a Run or RunE handler.
func (c *Command) Runnable() bool { return c.Run != nil || c.RunE != nil }

// HasSubCommands reports whether the command has any child commands.
func (c *Command) HasSubCommands() bool { return len(c.commands) > 0 }

// HasAvailableSubCommands reports whether any child command is visible and usable.
func (c *Command) HasAvailableSubCommands() bool {
	for _, sub := range c.commands {
		if sub.IsAvailableCommand() {
			return true
		}
	}
	return false
}

// IsAvailableCommand reports whether c should appear in help, docs, and completions.
func (c *Command) IsAvailableCommand() bool {
	if c.Hidden || c.Name() == "help" {
		return false
	}
	return c.Runnable() || c.HasAvailableSubCommands()
}

// HasIsolatedStartup reports whether c or any ancestor marks isolated startup.
func (c *Command) HasIsolatedStartup() bool {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.IsolatedStartup || cur.Annotations["isolated-startup"] == "true" {
			return true
		}
	}
	return false
}

// SkipsProfiling reports whether c or any ancestor disables profiling hooks.
func (c *Command) SkipsProfiling() bool {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.SkipProfiling {
			return true
		}
	}
	return false
}

// SetPreExecuteHook installs a root-level hook invoked with the resolved target
// command after flag parsing, help/version handling, and argument validation
// succeed (never invoked for --help, --version, invalid invocations, or __complete).
func (c *Command) SetPreExecuteHook(fn func(target *Command)) { c.preExecuteHook = fn }

// SetArgs sets the argument slice to execute. Passing nil reverts to os.Args[1:].
func (c *Command) SetArgs(a []string) { c.args = a }

// SetContext sets the context returned by Context().
func (c *Command) SetContext(ctx context.Context) { c.ctx = ctx }

// Context returns the command's context.
func (c *Command) Context() context.Context { return c.ctx }

// SetIn sets the input reader for this command tree.
func (c *Command) SetIn(r io.Reader) { c.in = r }

// SetOut sets the standard output writer for this command tree.
func (c *Command) SetOut(w io.Writer) { c.out = w }

// SetErr sets the error output writer for this command tree.
func (c *Command) SetErr(w io.Writer) { c.err = w }

// InOrStdin returns the configured input reader, inheriting from ancestors, or os.Stdin.
func (c *Command) InOrStdin() io.Reader {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.in != nil {
			return cur.in
		}
	}
	return os.Stdin
}

// OutOrStdout returns the configured output writer, inheriting from ancestors, or os.Stdout.
func (c *Command) OutOrStdout() io.Writer {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.out != nil {
			return cur.out
		}
	}
	return os.Stdout
}

// ErrOrStderr returns the configured error writer, inheriting from ancestors, or os.Stderr.
func (c *Command) ErrOrStderr() io.Writer {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.err != nil {
			return cur.err
		}
	}
	return os.Stderr
}

// Printf writes formatted output to OutOrStdout().
func (c *Command) Printf(format string, args ...any) {
	_, _ = fmt.Fprintf(c.OutOrStdout(), format, args...)
}

// Println writes a line to OutOrStdout().
func (c *Command) Println(args ...any) {
	_, _ = fmt.Fprintln(c.OutOrStdout(), args...)
}

// Flags returns the command's full FlagSet (local flags plus merged persistent flags).
func (c *Command) Flags() *FlagSet {
	if c.flags == nil {
		c.flags = NewFlagSet(c.Name(), ContinueOnError)
	}
	return c.flags
}

// PersistentFlags returns flags defined on c that are inherited by all descendants.
func (c *Command) PersistentFlags() *FlagSet {
	if c.pflags == nil {
		c.pflags = NewFlagSet(c.Name(), ContinueOnError)
	}
	return c.pflags
}

// InheritedFlags returns persistent flags inherited from ancestor commands.
func (c *Command) InheritedFlags() *FlagSet {
	c.mergePersistentFlags()
	if c.parentsPflags == nil {
		return NewFlagSet(c.Name(), ContinueOnError)
	}
	return c.parentsPflags
}

// LocalFlags returns flags defined locally on c (both non-persistent and persistent).
func (c *Command) LocalFlags() *FlagSet {
	c.mergePersistentFlags()
	local := NewFlagSet(c.Name(), ContinueOnError)
	c.Flags().VisitAll(func(f *Flag) {
		if c.parentsPflags != nil && c.parentsPflags.Lookup(f.Name) == f {
			return
		}
		if f.Shorthand != "" && c.Flags().ShorthandLookup(f.Shorthand) != f {
			local.addFlagWithoutShorthand(f)
			return
		}
		local.addFlag(f, true)
	})
	return local
}

// LocalNonPersistentFlags returns only the non-persistent flags registered directly on c.
func (c *Command) LocalNonPersistentFlags() *FlagSet {
	c.mergePersistentFlags()
	local := NewFlagSet(c.Name(), ContinueOnError)
	c.Flags().VisitAll(func(f *Flag) {
		if c.pflags != nil && c.pflags.Lookup(f.Name) == f {
			return
		}
		if c.parentsPflags != nil && c.parentsPflags.Lookup(f.Name) == f {
			return
		}
		local.addFlag(f, true)
	})
	return local
}

// NonInheritedFlags is an alias for LocalFlags.
func (c *Command) NonInheritedFlags() *FlagSet { return c.LocalFlags() }

// Flag looks up a flag by name across local, persistent, and inherited flags.
func (c *Command) Flag(name string) *Flag {
	if f := c.Flags().Lookup(name); f != nil {
		return f
	}
	if c.pflags != nil {
		if f := c.pflags.Lookup(name); f != nil {
			return f
		}
	}
	return c.InheritedFlags().Lookup(name)
}

func (c *Command) mergePersistentFlags() {
	c.updateParentsPflags()
	flags := c.Flags()
	if c.pflags != nil {
		c.pflags.VisitAll(func(f *Flag) {
			if flags.Lookup(f.Name) == nil {
				flags.addFlag(f, true)
			}
		})
	}
	if c.parentsPflags != nil {
		c.parentsPflags.VisitAll(func(f *Flag) {
			if flags.Lookup(f.Name) == nil {
				if f.Shorthand != "" && c.parentsPflags.ShorthandLookup(f.Shorthand) != f {
					flags.addFlagWithoutShorthand(f)
				} else {
					flags.addFlag(f, true)
				}
			}
		})
	}
}

func (c *Command) updateParentsPflags() {
	parents := NewFlagSet(c.Name(), ContinueOnError)
	for p := c.parent; p != nil; p = p.parent {
		if p.pflags == nil {
			continue
		}
		p.pflags.VisitAll(func(f *Flag) {
			if c.flags != nil && c.flags.Lookup(f.Name) != nil && c.flags.Lookup(f.Name) != f {
				return
			}
			if c.pflags != nil && c.pflags.Lookup(f.Name) != nil {
				return
			}
			if parents.Lookup(f.Name) != nil {
				return
			}
			shorthandTaken := f.Shorthand != "" &&
				((c.flags != nil && c.flags.ShorthandLookup(f.Shorthand) != nil && c.flags.ShorthandLookup(f.Shorthand) != f) ||
					(c.pflags != nil && c.pflags.ShorthandLookup(f.Shorthand) != nil && c.pflags.ShorthandLookup(f.Shorthand) != f))
			if shorthandTaken {
				parents.addFlagWithoutShorthand(f)
				return
			}
			parents.addFlag(f, true)
		})
	}
	c.parentsPflags = parents
}

func (c *Command) hasAnyAvailableFlags() bool {
	c.mergePersistentFlags()
	return c.Flags().HasAvailableFlags()
}

// MarkFlagRequired marks the named local or persistent flag as required.
func (c *Command) MarkFlagRequired(name string) error {
	flag := c.Flag(name)
	if flag == nil {
		return fmt.Errorf("no such flag -%s", name)
	}
	flag.Required = true
	return nil
}

// MarkFlagsMutuallyExclusive declares that at most one flag in flagNames may be set.
func (c *Command) MarkFlagsMutuallyExclusive(flagNames ...string) {
	if len(flagNames) < 2 {
		return
	}
	c.mutuallyExclusive = append(c.mutuallyExclusive, append([]string(nil), flagNames...))
}

// MarkFlagFilename instructs shell completion to filter filenames by the given extensions.
func (c *Command) MarkFlagFilename(name string, extensions ...string) error {
	flag := c.Flag(name)
	if flag == nil {
		return fmt.Errorf("no such flag -%s", name)
	}
	flag.FilenameExts = append([]string(nil), extensions...)
	return nil
}

// RegisterFlagCompletionFunc attaches a completion function to a flag on c.
func (c *Command) RegisterFlagCompletionFunc(flagName string, fn CompletionFunc) error {
	flag := c.Flag(flagName)
	if flag == nil {
		return fmt.Errorf("RegisterFlagCompletionFunc: flag %q does not exist", flagName)
	}
	flag.CompletionFunc = fn
	return nil
}

// ArgsLenAtDash returns the positional arg index where "--" appeared, or -1 if
// "--" was not provided, flags have not been parsed, or flag parsing is disabled.
func (c *Command) ArgsLenAtDash() int {
	if c.DisableFlagParsing || c.flags == nil || !c.flags.parsed {
		return -1
	}
	return c.flags.ArgsLenAtDash()
}

// ParseFlags merges persistent flags and parses args into c.Flags().
func (c *Command) ParseFlags(args []string) error {
	if c.DisableFlagParsing {
		return nil
	}
	c.mergePersistentFlags()
	c.Flags().SetOutput(c.ErrOrStderr())
	return c.Flags().Parse(args)
}

func (c *Command) findChild(name string) *Command {
	for _, sub := range c.commands {
		if sub.Name() == name || slices.Contains(sub.Aliases, name) {
			return sub
		}
	}
	return nil
}

// Find resolves the deepest matching subcommand for args without executing it.
func (c *Command) Find(args []string) (*Command, []string, error) {
	found, remaining := c.findInner(args)
	if found.Args == nil {
		return found, remaining, defaultArgsCheck(found, indexedValues(stripFlagsIndexed(remaining, found)))
	}
	return found, remaining, nil
}

func (c *Command) findInner(args []string) (*Command, []string) {
	if c.DisableFlagParsing {
		return c, args
	}
	nonFlags := stripFlagsIndexed(args, c)
	if len(nonFlags) == 0 {
		return c, args
	}
	first := nonFlags[0]
	if sub := c.findChild(first.value); sub != nil {
		return sub.findInner(removeAt(args, first.index))
	}
	return c, args
}

// Traverse walks the command tree while parsing each intermediate command's flags.
func (c *Command) Traverse(args []string) (*Command, []string, error) {
	c.mergePersistentFlags()
	var flags []string
	inFlag := false
	for i, arg := range args {
		if arg == "--" {
			return c, args, nil
		}
		if inFlag {
			inFlag = false
			flags = append(flags, arg)
			continue
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && !c.flagHasNoOptDefValMerged(arg[2:], false) {
				inFlag = true
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && len(arg) == 2 && !c.flagHasNoOptDefValMerged(arg[1:], true) {
				inFlag = true
			}
			continue
		}
		sub := c.findChild(arg)
		if sub == nil {
			return c, args, nil
		}
		if err := c.ParseFlags(flags); err != nil {
			return nil, args, err
		}
		return sub.Traverse(args[i+1:])
	}
	return c, args, nil
}

func (c *Command) flagHasNoOptDefValMerged(name string, short bool) bool {
	var f *Flag
	if short {
		f = c.Flags().ShorthandLookup(name)
	} else {
		f = c.Flags().Lookup(name)
	}
	if f != nil {
		return f.NoOptDefVal != ""
	}
	if !short && (name == "help" || (name == "version" && c.Version != "")) {
		return true
	}
	if short && (name == "h" || (name == "v" && c.Version != "")) {
		return true
	}
	return false
}

type indexedToken struct {
	index int
	value string
}

func stripFlagsIndexed(args []string, c *Command) []indexedToken {
	if len(args) == 0 {
		return nil
	}
	c.mergePersistentFlags()
	var out []indexedToken
	for i := 0; i < len(args); i++ {
		s := args[i]
		if s == "--" {
			break
		}
		if strings.HasPrefix(s, "--") && len(s) > 2 {
			if !strings.Contains(s, "=") && !c.flagHasNoOptDefValMerged(s[2:], false) {
				i++
			}
			continue
		}
		if strings.HasPrefix(s, "-") && len(s) > 1 {
			if !strings.Contains(s, "=") && shortArgNeedsNextToken(c, s[1:]) {
				i++
			}
			continue
		}
		out = append(out, indexedToken{index: i, value: s})
	}
	return out
}

// shortArgNeedsNextToken reports whether a short flag token (without leading "-")
// ends with a flag that expects its argument in the next argv token.
func shortArgNeedsNextToken(c *Command, shorthands string) bool {
	if strings.HasPrefix(shorthands, "test.") {
		return false
	}
	for len(shorthands) > 0 {
		ch := shorthands[0]
		rest := shorthands[1:]
		if len(rest) > 0 && rest[0] == '=' {
			return false
		}
		if c.flagHasNoOptDefValMerged(string(ch), true) {
			shorthands = rest
			continue
		}
		// Flag requires a value: if remaining chars exist, they are the attached value.
		return len(rest) == 0
	}
	return false
}

func indexedValues(tokens []indexedToken) []string {
	if len(tokens) == 0 {
		return nil
	}
	out := make([]string, len(tokens))
	for i, tok := range tokens {
		out[i] = tok.value
	}
	return out
}

func removeAt(args []string, index int) []string {
	out := make([]string, 0, len(args)-1)
	out = append(out, args[:index]...)
	out = append(out, args[index+1:]...)
	return out
}

// Execute runs the command tree using SetArgs or os.Args[1:].
func (c *Command) Execute() error {
	_, err := c.ExecuteC()
	return err
}

// ExecuteContext runs the command tree with the given context.
func (c *Command) ExecuteContext(ctx context.Context) error {
	c.SetContext(ctx)
	return c.Execute()
}

// ExecuteC resolves and executes the target command, returning the command and any error.
func (c *Command) ExecuteC() (*Command, error) {
	root := c.Root()
	if root.ctx == nil {
		root.ctx = context.Background()
	}
	args := root.args
	if args == nil {
		args = os.Args[1:]
	}

	// Intercept shell completion requests before startup/profiling hooks.
	if len(args) > 0 && isCompRequest(args[0]) {
		return root, root.executeCompletion(args[0], args[1:])
	}

	// Built-in "help [cmd...]" support, including after root persistent flags
	// such as "term-llm --stats help ask".
	if helpArgs, ok := root.matchBuiltinHelp(args); ok {
		target, _, err := root.Find(helpArgs)
		if err != nil {
			return target, root.reportError(target, err)
		}
		return target, target.Help()
	}

	target, remaining, findErr := root.Find(args)
	if findErr != nil {
		return target, root.reportError(target, findErr)
	}
	target.ctx = root.ctx
	return target, target.executeTarget(root, remaining)
}

func (c *Command) matchBuiltinHelp(args []string) ([]string, bool) {
	if !c.HasSubCommands() || c.findChild("help") != nil {
		return nil, false
	}
	nonFlags := stripFlagsIndexed(args, c)
	if len(nonFlags) == 0 || nonFlags[0].value != "help" {
		return nil, false
	}
	return args[nonFlags[0].index+1:], true
}

func (c *Command) executeTarget(root *Command, args []string) error {
	if !c.DisableFlagParsing {
		c.InitDefaultHelpFlag()
		c.InitDefaultVersionFlag()
		c.resetAutoFlags()
	}

	if err := c.ParseFlags(args); err != nil {
		if errors.Is(err, ErrHelp) {
			return c.Help()
		}
		return root.reportError(c, err)
	}

	if !c.DisableFlagParsing {
		if helpFlag := c.Flags().Lookup("help"); helpFlag != nil && helpFlag.autoGenerated && helpFlag.Changed {
			if v, err := c.Flags().GetBool("help"); err == nil && v {
				return c.Help()
			}
		}
		if versionFlag := c.Flags().Lookup("version"); versionFlag != nil && versionFlag.autoGenerated && versionFlag.Changed {
			if v, err := c.Flags().GetBool("version"); err == nil && v {
				_, err := fmt.Fprintf(c.OutOrStdout(), "%s version %s\n", c.Name(), c.Version)
				return err
			}
		}
	}

	posArgs := args
	if !c.DisableFlagParsing {
		posArgs = c.Flags().Args()
	}

	if !c.Runnable() {
		if len(posArgs) > 0 {
			return root.reportError(c, defaultArgsCheck(c, posArgs))
		}
		return c.Help()
	}

	if !c.DisableFlagParsing {
		if err := c.validateFlags(); err != nil {
			return root.reportError(c, err)
		}
	}

	if err := c.ValidateArgs(posArgs); err != nil {
		return root.reportError(c, err)
	}

	if root.preExecuteHook != nil {
		root.preExecuteHook(c)
	}

	if pre := c.nearestPersistentPreRunE(); pre != nil {
		if err := pre(c, posArgs); err != nil {
			return root.reportError(c, err)
		}
	}

	var runErr error
	if c.RunE != nil {
		runErr = c.RunE(c, posArgs)
	} else if c.Run != nil {
		c.Run(c, posArgs)
	}
	if runErr != nil {
		return root.reportError(c, runErr)
	}

	if post := c.nearestPersistentPostRunE(); post != nil {
		if err := post(c, posArgs); err != nil {
			return root.reportError(c, err)
		}
	}
	return nil
}

func (c *Command) resetAutoFlags() {
	for _, name := range []string{"help", "version"} {
		if f := c.Flags().Lookup(name); f != nil && f.autoGenerated {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	}
}

func (c *Command) validateFlags() error {
	if err := c.validateMutuallyExclusive(); err != nil {
		return err
	}
	var missing []string
	c.Flags().VisitAll(func(f *Flag) {
		if f.Required && !f.Changed {
			missing = append(missing, fmt.Sprintf("%q", f.Name))
		}
	})
	if len(missing) > 0 {
		return fmt.Errorf("required flag(s) %s not set", strings.Join(missing, ", "))
	}
	return nil
}

func (c *Command) validateMutuallyExclusive() error {
	for cur := c; cur != nil; cur = cur.parent {
		for _, group := range cur.mutuallyExclusive {
			var set []string
			for _, name := range group {
				if c.Flags().Changed(name) {
					set = append(set, name)
				}
			}
			if len(set) > 1 {
				return fmt.Errorf("if any flags in the group [%s] are set none of the others can be; [%s] were all set",
					strings.Join(group, " "), strings.Join(set, " "))
			}
		}
	}
	return nil
}

// ValidateArgs runs the command's Args validator or the default subcommand check.
func (c *Command) ValidateArgs(args []string) error {
	if c.Args != nil {
		return c.Args(c, args)
	}
	return defaultArgsCheck(c, args)
}

func (c *Command) nearestPersistentPreRunE() func(*Command, []string) error {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.PersistentPreRunE != nil {
			return cur.PersistentPreRunE
		}
	}
	return nil
}

func (c *Command) nearestPersistentPostRunE() func(*Command, []string) error {
	for cur := c; cur != nil; cur = cur.parent {
		if cur.PersistentPostRunE != nil {
			return cur.PersistentPostRunE
		}
	}
	return nil
}

func (c *Command) reportError(target *Command, err error) error {
	if err == nil {
		return nil
	}
	if !c.isSilenceErrors(target) {
		_, _ = fmt.Fprintf(target.ErrOrStderr(), "Error: %s\n", err.Error())
	}
	if !c.isSilenceUsage(target) {
		_ = target.Usage()
	}
	return err
}

func (c *Command) isSilenceErrors(target *Command) bool {
	for cur := target; cur != nil; cur = cur.parent {
		if cur.SilenceErrors {
			return true
		}
	}
	return c.SilenceErrors
}

func (c *Command) isSilenceUsage(target *Command) bool {
	for cur := target; cur != nil; cur = cur.parent {
		if cur.SilenceUsage {
			return true
		}
	}
	return c.SilenceUsage
}
