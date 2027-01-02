package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func runComp(t *testing.T, root *Command, request string, args ...string) ([]string, string) {
	t.Helper()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(append([]string{request}, args...))
	must.NoErr(t, root.Execute())
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) == 0 {
		t.Fatal("empty completion output")
	}
	directive := lines[len(lines)-1]
	items := lines[:len(lines)-1]
	if len(items) == 1 && items[0] == "" {
		items = nil
	}
	return items, directive
}

func TestCompletionProtocol(t *testing.T) {
	preRan := false
	root := &Command{
		Use:   "term-llm",
		Short: "Root",
		PersistentPreRunE: func(*Command, []string) error {
			preRan = true
			return nil
		},
	}
	root.PersistentFlags().Bool("stats", false, "show stats")

	var provider string
	var maxTurns int
	ask := &Command{
		Use:   "ask",
		Short: "Ask model",
		RunE:  func(*Command, []string) error { return nil },
	}
	ask.Flags().StringVarP(&provider, "provider", "p", "", "provider")
	ask.Flags().String("model", "", "model")
	ask.Flags().IntVar(&maxTurns, "max-turns", 10, "max turns")
	ask.Flags().StringArray("mcp-config", nil, "mcp config")
	must.NoErr(t, ask.MarkFlagFilename("mcp-config", "json"))
	must.NoErr(t, ask.RegisterFlagCompletionFunc("provider", func(_ *Command, _ []string, toComplete string) ([]Completion, ShellCompDirective) {
		var out []Completion
		for _, p := range []string{"openai", "anthropic", "-dash-provider"} {
			if strings.HasPrefix(p, toComplete) {
				out = append(out, p)
			}
		}
		return out, ShellCompDirectiveNoFileComp | ShellCompDirectiveNoSpace
	}))
	must.NoErr(t, ask.RegisterFlagCompletionFunc("model", func(cmd *Command, _ []string, _ string) ([]Completion, ShellCompDirective) {
		p, _ := cmd.Flags().GetString("provider")
		if p == "openai" {
			return []Completion{"gpt-6"}, ShellCompDirectiveNoFileComp
		}
		return []Completion{"claude"}, ShellCompDirectiveNoFileComp
	}))

	notify := &Command{
		Use:               "notify",
		Short:             "Send notification",
		ValidArgsFunction: NoFileCompletions,
		RunE:              func(*Command, []string) error { return nil },
	}
	telegram := &Command{
		Use:               "telegram",
		Short:             "Telegram target",
		ValidArgsFunction: NoFileCompletions,
		RunE:              func(*Command, []string) error { return nil },
	}
	telegram.Flags().Int64("chat-id", 0, "chat id")
	must.NoErr(t, telegram.MarkFlagRequired("chat-id"))
	notify.AddCommand(telegram)

	root.AddCommand(ask, notify)

	// Subcommand completion includes descriptions for __complete (including built-in help)
	items, dir := runComp(t, root, ShellCompRequestCmd, "")
	if dir != ":4" || !slices.Equal(items, []string{"ask\tAsk model", "notify\tSend notification", "help\tHelp about any command"}) {
		t.Fatalf("root comps = %v %s", items, dir)
	}
	if preRan {
		t.Fatal("PersistentPreRunE must not run during __complete")
	}

	// Built-in help completion
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "help", "a")
	if dir != ":4" || !slices.Equal(items, []string{"ask"}) {
		t.Fatalf("help comps = %v %s", items, dir)
	}

	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "a")
	if dir != ":4" || !slices.Equal(items, []string{"ask"}) {
		t.Fatalf("prefix comps = %v %s", items, dir)
	}

	// Flag value completion + preceding flag parsed into FlagSet
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "-p", "o")
	if dir != ":6" || !slices.Equal(items, []string{"openai"}) {
		t.Fatalf("flag val comps = %v %s", items, dir)
	}
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "--provider=openai", "--model", "")
	if dir != ":4" || !slices.Equal(items, []string{"gpt-6"}) {
		t.Fatalf("dependent flag val comps = %v %s", items, dir)
	}

	// State isolation: previous completion must NOT leave --provider marked Changed or set!
	if provider != "" || ask.Flags().Changed("provider") {
		t.Fatalf("completion polluted live state: provider=%q changed=%v", provider, ask.Flags().Changed("provider"))
	}
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "--prov")
	if dir != ":4" || !slices.Equal(items, []string{"--provider"}) {
		t.Fatalf("second completion lost --provider due to stale state: %v %s", items, dir)
	}

	// Attached short values (-popenai) and negative numbers (--max-turns -1) must not be misread as shorthands!
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "-popenai", "--model", "")
	if dir != ":4" || !slices.Equal(items, []string{"gpt-6"}) {
		t.Fatalf("attached short value completion = %v %s", items, dir)
	}
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "--max-turns", "-1", "--prov")
	if dir != ":4" || !slices.Equal(items, []string{"--provider"}) {
		t.Fatalf("negative flag value completion = %v %s", items, dir)
	}
	// Pending flag value starting with "-" completes the flag value, not flag names.
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "--provider", "-")
	if dir != ":6" || !slices.Equal(items, []string{"-dash-provider"}) {
		t.Fatalf("dash-prefixed flag value completion = %v %s", items, dir)
	}

	// Filename extension filter
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "ask", "--mcp-config", "")
	if dir != ":8" || !slices.Equal(items, []string{"json"}) {
		t.Fatalf("filename filter comps = %v %s", items, dir)
	}

	// Required flag suggested when cursor is empty, suppressed when typing non-flag
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "notify", "telegram", "")
	if dir != ":4" || !slices.Equal(items, []string{"--chat-id"}) {
		t.Fatalf("required flag comps = %v %s", items, dir)
	}
	items, dir = runComp(t, root, ShellCompNoDescRequestCmd, "notify", "telegram", "hello")
	if dir != ":4" || len(items) != 0 {
		t.Fatalf("non-flag after required flag = %v %s", items, dir)
	}
}

func TestCompletionScriptsSyntax(t *testing.T) {
	root := &Command{Use: "term-llm", Short: "Toolkit"}

	var bashBuf, zshBuf, fishBuf, psBuf bytes.Buffer
	must.NoErr(t, root.GenBashCompletion(&bashBuf))
	must.NoErr(t, root.GenZshCompletion(&zshBuf))
	must.NoErr(t, root.GenFishCompletion(&fishBuf, true))
	must.NoErr(t, root.GenPowerShellCompletionWithDesc(&psBuf))

	if !strings.Contains(bashBuf.String(), "term-llm") || strings.Contains(bashBuf.String(), "{{") {
		t.Fatalf("malformed bash script:\n%s", bashBuf.String())
	}
	if !strings.Contains(zshBuf.String(), "#compdef term-llm") || !strings.Contains(zshBuf.String(), "_term-llm()") || strings.Contains(zshBuf.String(), "{{") {
		t.Fatalf("malformed zsh script:\n%s", zshBuf.String())
	}
	if !strings.Contains(fishBuf.String(), "complete -c term-llm") || strings.Contains(fishBuf.String(), "{{") {
		t.Fatalf("malformed fish script:\n%s", fishBuf.String())
	}
	if !strings.Contains(psBuf.String(), "Register-ArgumentCompleter -Native") || strings.Contains(psBuf.String(), "{{") {
		t.Fatalf("malformed powershell script:\n%s", psBuf.String())
	}

	for _, check := range []struct {
		shell  string
		args   []string
		script string
	}{
		{"bash", []string{"-n"}, bashBuf.String()},
		{"zsh", []string{"-n"}, zshBuf.String()},
		{"fish", []string{"--no-execute"}, fishBuf.String()},
	} {
		path, err := exec.LookPath(check.shell)
		if err != nil {
			continue
		}
		cmd := exec.Command(path, check.args...)
		cmd.Stdin = strings.NewReader(check.script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s syntax check failed: %v\n%s", check.shell, err, out)
		}
	}
}

func TestBashCompletionRuntime(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	root := &Command{Use: "term-llm"}
	var script bytes.Buffer
	must.NoErr(t, root.GenBashCompletion(&script))

	t.Run("colon trimming with split COMP_WORDS", func(t *testing.T) {
		driver := script.String() + `
term-llm() {
    printf 'ARGS:%s\n' "$*" >&2
    printf '%s\n' "openai:gpt-6" "openai:gpt-6-mini" ":6"
}
COMP_WORDBREAKS=' "'$'\t''><=;|&(:'
COMP_WORDS=(term-llm ask -p openai : gpt)
COMP_CWORD=5
__term_llm_complete
printf '%s\n' "${COMPREPLY[@]}"
`
		out, err := exec.Command(bashPath, "-c", driver).Output()
		must.NoErr(t, err)
		if got := strings.Fields(string(out)); !slices.Equal(got, []string{"gpt-6", "gpt-6-mini"}) {
			t.Fatalf("COMPREPLY = %v, want [gpt-6 gpt-6-mini]", got)
		}
	})

	t.Run("inline flag does not duplicate prefix when equals in COMP_WORDBREAKS", func(t *testing.T) {
		driver := script.String() + `
term-llm() {
    printf '%s\n' "openai" "anthropic" ":4"
}
COMP_WORDBREAKS=' "'$'\t''><=;|&(:'
COMP_WORDS=(term-llm ask --provider = op)
COMP_CWORD=4
__term_llm_complete
printf '%s\n' "${COMPREPLY[@]}"
`
		out, err := exec.Command(bashPath, "-c", driver).Output()
		must.NoErr(t, err)
		if got := strings.Fields(string(out)); !slices.Equal(got, []string{"openai"}) {
			t.Fatalf("COMPREPLY = %v, want [openai]", got)
		}
	})

	t.Run("inline flag keeps prefix when equals absent from COMP_WORDBREAKS", func(t *testing.T) {
		driver := script.String() + `
term-llm() {
    printf '%s\n' "openai" "anthropic" ":4"
}
COMP_WORDBREAKS=' "'$'\t''><;|&(:'
COMP_WORDS=(term-llm ask "--provider=op")
COMP_CWORD=2
__term_llm_complete
printf '%s\n' "${COMPREPLY[@]}"
`
		out, err := exec.Command(bashPath, "-c", driver).Output()
		must.NoErr(t, err)
		if got := strings.Fields(string(out)); !slices.Equal(got, []string{"--provider=openai"}) {
			t.Fatalf("COMPREPLY = %v, want [--provider=openai]", got)
		}
	})

	t.Run("escapes shell metacharacters, preserves dirs with spaces, and expands tilde dirs", func(t *testing.T) {
		tmp := t.TempDir()
		must.NoErr(t, os.Mkdir(filepath.Join(tmp, "Project Files"), 0o755))
		must.NoErr(t, os.Mkdir(filepath.Join(tmp, "confdir"), 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(tmp, "mcp.json"), []byte("{}"), 0o600))
		must.NoErr(t, os.WriteFile(filepath.Join(tmp, "notes.txt"), []byte("hi"), 0o600))

		driver := script.String() + `
term-llm() {
    if [[ "$2" == "meta" ]]; then
        printf '%s\n' 'my session$(id)' ':4'
    elif [[ "$2" == "dirs" ]]; then
        printf '%s\n' ':16'
    else
        printf '%s\n' 'json' ':8'
    fi
}
COMP_WORDBREAKS=' "'$'\t''><=;|&(:'
COMP_WORDS=(term-llm meta "my")
COMP_CWORD=2
__term_llm_complete
printf 'META:%s\n' "${COMPREPLY[0]}"

cd "` + tmp + `"
COMP_WORDS=(term-llm dirs "Proj")
COMP_CWORD=2
__term_llm_complete
printf 'DIR_COUNT:%d\nDIR0:%s\n' "${#COMPREPLY[@]}" "${COMPREPLY[0]}"

COMP_WORDS=(term-llm ext --mcp-config = "")
COMP_CWORD=4
__term_llm_complete
printf 'EXT:%s\n' "${COMPREPLY[@]}"

HOME="` + tmp + `"
COMP_WORDS=(term-llm ext --mcp-config = "~/conf")
COMP_CWORD=4
__term_llm_complete
printf 'TILDE_EXT:%s\n' "${COMPREPLY[@]}"
`
		out, err := exec.Command(bashPath, "-c", driver).CombinedOutput()
		must.NoErr(t, err, string(out))
		text := string(out)
		if !strings.Contains(text, `META:my\ session\$\(id\)`) {
			t.Fatalf("expected escaped metacharacters, got:\n%s", text)
		}
		if !strings.Contains(text, "DIR_COUNT:1\nDIR0:Project Files\n") {
			t.Fatalf("directory with space was split:\n%s", text)
		}
		if !strings.Contains(text, "EXT:mcp.json") || strings.Contains(text, "notes.txt") {
			t.Fatalf("extension filter broken:\n%s", text)
		}
		if !strings.Contains(text, "TILDE_EXT:~/confdir") {
			t.Fatalf("tilde directory under FilterFileExt was dropped:\n%s", text)
		}
	})
}

func TestZshCompletionRuntime(t *testing.T) {
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not found")
	}
	root := &Command{Use: "term-llm"}
	var script bytes.Buffer
	must.NoErr(t, root.GenZshCompletion(&script))

	// Write _term-llm to a temp fpath dir and verify first-invocation autoload,
	// multi-word arg splitting, multi-candidate preservation, NoSpace -S '',
	// and compset -P '*=' for --file=foo!
	dir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "_term-llm"), script.Bytes(), 0o644))
	callLog := filepath.Join(dir, "calls.log")

	// Also test ~/bin/term-llm tilde expansion on the command word and unquoting of '5'.
	binDir := filepath.Join(dir, "bin")
	must.NoErr(t, os.MkdirAll(binDir, 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(binDir, "term-llm"), []byte("#!/bin/sh\nprintf 'TILDE_CMD:%s\\n' \"$*\" >> \""+callLog+"\"\nprintf 'ok\\n:4\\n'\n"), 0o755))

	driver := `
HOME="` + dir + `"
fpath=("` + dir + `" $fpath)
autoload -Uz _term-llm
compdef() { : }
compset() { printf 'COMPSET:%s\n' "$*"; }
_files() { printf 'FILES:%s\n' "$*"; }
_path_files() { printf 'PATHFILES:%s\n' "$*"; }
_describe() {
    printf 'DESCRIBE_ARGC:%d\n' "$#"
    local i=1
    for a in "$@"; do
        printf 'DESCRIBE_ARG_%d:<%s>\n' "$i" "$a"
        ((i++))
    done
    for a in "$@"; do
        if [[ "$a" == "completions" ]]; then
            printf 'COMP_COUNT:%d\n' "${#completions}"
            printf 'COMP:%s\n' "${completions[@]}"
        fi
    done
}
term-llm() {
    {
        printf 'CALL_ARGC:%d\n' "$#"
        for a in "$@"; do printf 'CALL_ARG:<%s>\n' "$a"; done
    } >> "` + callLog + `"
    if [[ "$2" == "ext" ]]; then
        printf '%s\n' "json" "yaml" ":8"
    else
        printf '%s\n' "openai:gpt-6	OpenAI model" "openai:gpt-6-mini	Small model" ":6"
    fi
}

# 1. First autoloaded invocation with multiple words and NoSpace (bit 2)
words=(term-llm ask --pro)
CURRENT=3
_term-llm

# 2. Inline flag with FilterFileExt (bit 8)
words=(term-llm ext --mcp-config=foo)
CURRENT=3
_term-llm

# 3. Tilde-prefixed binary path and quoted previous arg
words=('~/bin/term-llm' ask --max-turns "'5'" --pro)
CURRENT=5
_term-llm
cat "` + callLog + `"
`
	out, err := exec.Command(zshPath, "-f", "-c", driver).CombinedOutput()
	must.NoErr(t, err, string(out))
	text := string(out)
	for _, want := range []string{
		"CALL_ARGC:3\nCALL_ARG:<__complete>\nCALL_ARG:<ask>\nCALL_ARG:<--pro>\n",
		"COMP_COUNT:2\n",
		"DESCRIBE_ARG_5:<-S>\nDESCRIBE_ARG_6:<>\n",
		"COMPSET:-P 1 *=\n",
		"FILES:-g *.(json|yaml)\n",
		"TILDE_CMD:__complete ask --max-turns 5 --pro\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("zsh runtime output missing %q:\n%s", want, text)
		}
	}
}

func TestFishCompletionRuntime(t *testing.T) {
	fishPath, err := exec.LookPath("fish")
	if err != nil {
		t.Skip("fish not found")
	}
	root := &Command{Use: "term-llm"}
	var script bytes.Buffer
	must.NoErr(t, root.GenFishCompletion(&script, true))

	tmp := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(tmp, "term-llm.fish"), script.Bytes(), 0o644))
	must.NoErr(t, os.WriteFile(filepath.Join(tmp, "mcp.json"), []byte("{}"), 0o600))
	must.NoErr(t, os.WriteFile(filepath.Join(tmp, "notes.txt"), []byte("hi"), 0o600))
	binDir := filepath.Join(tmp, "bin")
	must.NoErr(t, os.MkdirAll(binDir, 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(binDir, "term-llm"), []byte("#!/bin/sh\nprintf 'from-tilde\\n:4\\n'\n"), 0o755))

	driver := `
set -gx HOME "` + tmp + `"
source "` + filepath.Join(tmp, "term-llm.fish") + `"
function term-llm
    if test "$argv[2]" = "empty"
        echo ":4"
    else if test "$argv[2]" = "ext"
        echo "json"
        echo ":8"
    else
        echo "openai"
        echo "anthropic"
        echo ":4"
    end
end

# 1. Inline --provider= with zero matches must NOT emit --provider=:4
function commandline
    if test "$argv[1]" = "-opc"
        printf '%s\n' term-llm empty
    else
        printf '%s' '--provider='
    end
end
__term_llm_clear_perform_completion_once_result
__term_llm_prepare_completions
echo "EMPTY_COUNT:"(count $__term_llm_comp_results)

# 2. Inline --mcp-config= with extension filter matches mcp.json with prefix intact
cd "` + tmp + `"
function commandline
    if test "$argv[1]" = "-opc"
        printf '%s\n' term-llm ext
    else
        printf '%s' '--mcp-config='
    end
end
__term_llm_clear_perform_completion_once_result
__term_llm_prepare_completions
for r in $__term_llm_comp_results
    echo "EXT:$r"
end

# 3. Tilde-prefixed binary ~/bin/term-llm executes cleanly without eval
function commandline
    if test "$argv[1]" = "-opc"
        printf '%s\n' '~/bin/term-llm' ask
    else
        printf '%s' ''
    end
end
__term_llm_clear_perform_completion_once_result
__term_llm_prepare_completions
for r in $__term_llm_comp_results
    echo "TILDE:$r"
end
`
	out, err := exec.Command(fishPath, "--no-config", "-c", driver).CombinedOutput()
	must.NoErr(t, err, string(out))
	text := string(out)
	if !strings.Contains(text, "EMPTY_COUNT:0\n") {
		t.Fatalf("fish empty inline completion leaked directive:\n%s", text)
	}
	if !strings.Contains(text, "EXT:--mcp-config=mcp.json") || strings.Contains(text, "--mcp-config=json") {
		t.Fatalf("fish extension completion failed:\n%s", text)
	}
	if !strings.Contains(text, "TILDE:from-tilde\n") {
		t.Fatalf("fish ~/bin/term-llm tilde expansion failed:\n%s", text)
	}
}
