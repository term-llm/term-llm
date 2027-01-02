package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCommandRoutingPersistentFlagsAndValidation(t *testing.T) {
	var globalStats bool
	var localModel string
	var gotArgs []string
	var preRan, postRan bool

	root := &Command{
		Use:     "app",
		Short:   "Root app",
		Version: "1.2.3",
		PersistentPreRunE: func(cmd *Command, args []string) error {
			preRan = true
			return nil
		},
		PersistentPostRunE: func(cmd *Command, args []string) error {
			postRan = true
			return nil
		},
	}
	root.PersistentFlags().BoolVar(&globalStats, "stats", false, "show stats")

	ask := &Command{
		Use:   "ask <prompt>",
		Short: "Ask a question",
		Args:  ExactArgs(1),
		RunE: func(cmd *Command, args []string) error {
			gotArgs = args
			return nil
		},
	}
	ask.Flags().StringVarP(&localModel, "model", "m", "", "model name")
	must.NoErr(t, ask.MarkFlagRequired("model"))
	root.AddCommand(ask)

	// Missing required flag fails
	root.SetErr(&bytes.Buffer{})
	root.SetOut(&bytes.Buffer{})
	root.SetArgs([]string{"ask", "hello"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), `required flag(s) "model" not set`) {
		t.Fatalf("expected required flag error, got %v", err)
	}

	// Valid invocation
	root.SetArgs([]string{"--stats", "ask", "-m", "gpt", "hello"})
	must.NoErr(t, root.Execute())
	if !globalStats || localModel != "gpt" || len(gotArgs) != 1 || gotArgs[0] != "hello" || !preRan || !postRan {
		t.Fatalf("unexpected state: stats=%v model=%q args=%v pre=%v post=%v", globalStats, localModel, gotArgs, preRan, postRan)
	}

	// Version flag works cleanly after previous execution
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"--version"})
	must.NoErr(t, root.Execute())
	if got := out.String(); got != "app version 1.2.3\n" {
		t.Fatalf("version output = %q", got)
	}
}

func TestCommandMutuallyExclusiveAndSuggestions(t *testing.T) {
	var a, b bool
	root := &Command{Use: "app", SilenceErrors: true}
	sub := &Command{
		Use:   "models",
		Short: "List models",
		RunE:  func(*Command, []string) error { return nil },
	}
	sub.Flags().BoolVar(&a, "stale", false, "stale")
	sub.Flags().BoolVar(&b, "refresh", false, "refresh")
	sub.MarkFlagsMutuallyExclusive("stale", "refresh")
	root.AddCommand(sub)

	root.SetArgs([]string{"models", "--stale", "--refresh"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "none of the others can be") {
		t.Fatalf("expected mutually exclusive error, got %v", err)
	}

	root.SetArgs([]string{"modles"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), `unknown command "modles"`) || !strings.Contains(err.Error(), "models") {
		t.Fatalf("expected typo suggestion for models, got %v", err)
	}
}

func TestCommandInheritableTraitsAndDisableFlagParsing(t *testing.T) {
	root := &Command{Use: "app"}
	proxy := &Command{Use: "proxy", IsolatedStartup: true, SkipProfiling: true}
	run := &Command{Use: "run"}
	var gotArgs []string
	leaf := &Command{
		Use:                "exec",
		DisableFlagParsing: true,
		RunE: func(cmd *Command, args []string) error {
			gotArgs = args
			return nil
		},
	}
	run.AddCommand(leaf)
	proxy.AddCommand(run)
	root.AddCommand(proxy)

	if !leaf.HasIsolatedStartup() || !leaf.SkipsProfiling() {
		t.Fatal("expected leaf to inherit IsolatedStartup and SkipProfiling from proxy")
	}

	ctx := context.WithValue(context.Background(), struct{}{}, "v")
	root.SetArgs([]string{"proxy", "run", "exec", "box", "ls", "-la", "--unknown"})
	must.NoErr(t, root.ExecuteContext(ctx))
	want := []string{"box", "ls", "-la", "--unknown"}
	if strings.Join(gotArgs, "|") != strings.Join(want, "|") {
		t.Fatalf("gotArgs = %v, want %v", gotArgs, want)
	}
}

func TestCommandLocalNonPersistentAndInheritedFlags(t *testing.T) {
	root := &Command{Use: "app"}
	root.PersistentFlags().Bool("global", false, "global")
	sub := &Command{Use: "memory"}
	sub.PersistentFlags().String("db", "", "db")
	sub.Flags().Bool("local-only", false, "local")
	leaf := &Command{Use: "list", RunE: func(*Command, []string) error { return nil }}
	leaf.Flags().Int("limit", 10, "limit")
	sub.AddCommand(leaf)
	root.AddCommand(sub)

	if sub.LocalNonPersistentFlags().Lookup("db") != nil {
		t.Fatal("LocalNonPersistentFlags must exclude PersistentFlags")
	}
	if sub.LocalNonPersistentFlags().Lookup("global") != nil {
		t.Fatal("LocalNonPersistentFlags must exclude InheritedFlags")
	}
	if sub.LocalNonPersistentFlags().Lookup("local-only") == nil {
		t.Fatal("LocalNonPersistentFlags missing local-only")
	}
	if leaf.InheritedFlags().Lookup("db") == nil || leaf.InheritedFlags().Lookup("global") == nil {
		t.Fatal("leaf InheritedFlags missing db or global")
	}
	if leaf.InheritedFlags().Lookup("local-only") != nil {
		t.Fatal("leaf InheritedFlags must not include parent non-persistent flag")
	}
}

func TestCommandHelpSubcommandAndCustomHelpFunc(t *testing.T) {
	root := &Command{Use: "term-llm", Short: "Toolkit"}
	root.PersistentFlags().Bool("stats", false, "stats")
	sub := &Command{Use: "ask [prompt]", Short: "Ask something", RunE: func(*Command, []string) error { return nil }}
	sub.Flags().StringP("provider", "p", "", "provider")
	root.AddCommand(sub)

	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"help", "ask"})
	must.NoErr(t, root.Execute())
	help := out.String()
	for _, want := range []string{"Ask something", "Usage:\n  term-llm ask [prompt] [flags]", "--provider", "Global Flags:", "--stats"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help missing %q:\n%s", want, help)
		}
	}

	// Built-in help also works after root persistent flags.
	out.Reset()
	root.SetArgs([]string{"--stats", "help", "ask"})
	must.NoErr(t, root.Execute())
	if !strings.Contains(out.String(), "Ask something") {
		t.Fatalf("help after persistent flag failed:\n%s", out.String())
	}
}

func TestPreExecuteHookTiming(t *testing.T) {
	hookCalls := 0
	root := &Command{Use: "app", Version: "1.0.0", SilenceErrors: true, SilenceUsage: true}
	root.SetPreExecuteHook(func(*Command) { hookCalls++ })

	var req string
	runnable := &Command{Use: "run", Short: "Run", RunE: func(*Command, []string) error { return nil }}
	runnable.Flags().StringVar(&req, "req", "", "required")
	must.NoErr(t, runnable.MarkFlagRequired("req"))

	parentOnly := &Command{Use: "group", Short: "Group"}
	parentOnly.AddCommand(&Command{Use: "leaf", Short: "Leaf", RunE: func(*Command, []string) error { return nil }})
	root.AddCommand(runnable, parentOnly)
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})

	for _, tc := range []struct {
		name      string
		args      []string
		wantCalls int
		wantErr   bool
	}{
		{"root no args", []string{}, 0, false},
		{"root --help", []string{"--help"}, 0, false},
		{"root --version", []string{"--version"}, 0, false},
		{"builtin help", []string{"help", "run"}, 0, false},
		{"subcmd --help", []string{"run", "--help"}, 0, false},
		{"unknown cmd", []string{"bogus"}, 0, true},
		{"unknown flag", []string{"run", "--bogus"}, 0, true},
		{"missing required flag", []string{"run"}, 0, true},
		{"non-runnable group", []string{"group"}, 0, false},
		{"__complete", []string{ShellCompRequestCmd, ""}, 0, false},
		{"__completeNoDesc", []string{ShellCompNoDescRequestCmd, "run", ""}, 0, false},
		{"valid runnable", []string{"run", "--req", "ok"}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookCalls = 0
			req = ""
			runnable.Flags().Lookup("req").Changed = false
			root.SetArgs(tc.args)
			err := root.Execute()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if hookCalls != tc.wantCalls {
				t.Fatalf("hookCalls = %d, want %d", hookCalls, tc.wantCalls)
			}
		})
	}
}

func TestFindDoesNotStripMatchingFlagValue(t *testing.T) {
	var db string
	var stats bool
	var gotArgs []string
	root := &Command{Use: "term-llm"}
	root.PersistentFlags().StringVar(&db, "session-db", "", "db")
	root.PersistentFlags().BoolVar(&stats, "stats", false, "stats")
	ask := &Command{
		Use:   "ask",
		Short: "Ask",
		RunE: func(_ *Command, args []string) error {
			gotArgs = args
			return nil
		},
	}
	root.AddCommand(ask)

	root.SetArgs([]string{"--session-db", "ask", "--stats", "ask", "hello"})
	must.NoErr(t, root.Execute())
	if db != "ask" || !stats || len(gotArgs) != 1 || gotArgs[0] != "hello" {
		t.Fatalf("db=%q stats=%v args=%v, want db=ask stats=true args=[hello]", db, stats, gotArgs)
	}
}

func TestInheritedShorthandShadowingPreservesFlagIdentity(t *testing.T) {
	var globalVal, groupVal string
	root := &Command{Use: "app"}
	root.PersistentFlags().StringVarP(&globalVal, "global", "g", "", "global")
	child := &Command{Use: "sub", Short: "Sub", RunE: func(*Command, []string) error { return nil }}
	child.Flags().StringVarP(&groupVal, "group", "g", "", "group")
	root.AddCommand(child)

	root.SetArgs([]string{"sub", "-g", "local-val", "--global", "root-val"})
	must.NoErr(t, root.Execute())

	if groupVal != "local-val" || globalVal != "root-val" {
		t.Fatalf("group=%q global=%q", groupVal, globalVal)
	}
	if !root.PersistentFlags().Changed("global") {
		t.Fatal("root persistent --global flag did not observe Changed=true")
	}
	if child.LocalNonPersistentFlags().Lookup("global") != nil {
		t.Fatal("shadowed inherited --global must not be classified as LocalNonPersistent")
	}
	if strings.Contains(child.InheritedFlags().FlagUsages(), "-g, --global") {
		t.Fatalf("shadowed shorthand -g should not appear on Global Flags:\n%s", child.InheritedFlags().FlagUsages())
	}
}

func TestArgsLenAtDashAndSilenceUsage(t *testing.T) {
	unparsed := &Command{Use: "fresh"}
	if got := unparsed.ArgsLenAtDash(); got != -1 {
		t.Fatalf("unparsed ArgsLenAtDash = %d, want -1", got)
	}
	disabled := &Command{Use: "exec", DisableFlagParsing: true}
	must.NoErr(t, disabled.ParseFlags([]string{"--", "foo"}))
	if got := disabled.ArgsLenAtDash(); got != -1 {
		t.Fatalf("disabled ArgsLenAtDash = %d, want -1", got)
	}

	var errBuf bytes.Buffer
	noisy := &Command{Use: "noisy", Args: ExactArgs(1), RunE: func(*Command, []string) error { return nil }}
	noisy.SetErr(&errBuf)
	noisy.SetArgs([]string{})
	if err := noisy.Execute(); err == nil {
		t.Fatal("expected arg error")
	}
	if !strings.Contains(errBuf.String(), "Usage:") {
		t.Fatalf("expected Usage when SilenceUsage=false, got:\n%s", errBuf.String())
	}
}

func TestCommandHelpGroups(t *testing.T) {
	root := &Command{Use: "app", Short: "Root"}
	root.AddGroup(
		&Group{ID: "core", Title: "Core Commands:"},
		&Group{ID: "ops", Title: "Ops Commands:"},
	)
	root.AddCommand(
		&Command{Use: "chat", Short: "Chat", GroupID: "core", RunE: func(*Command, []string) error { return nil }},
		&Command{Use: "serve", Short: "Serve", GroupID: "ops", RunE: func(*Command, []string) error { return nil }},
		&Command{Use: "misc", Short: "Misc", RunE: func(*Command, []string) error { return nil }},
	)
	var out bytes.Buffer
	root.SetOut(&out)
	must.NoErr(t, root.Help())
	help := out.String()
	for _, want := range []string{"Core Commands:\n  chat", "Ops Commands:\n  serve", "Additional Commands:\n  misc"} {
		if !strings.Contains(help, want) {
			t.Fatalf("grouped help missing %q:\n%s", want, help)
		}
	}
}
