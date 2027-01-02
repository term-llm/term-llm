package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/exitcode"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWriteRootErrorSanitizesTerminalControls(t *testing.T) {
	var output bytes.Buffer
	writeRootError(&output, fmt.Errorf("remote \x1b[31mfailure\x1b[0m\u009b2J"))

	if got, want := output.String(), "Error: remote failure\n"; got != want {
		t.Fatalf("writeRootError() = %q, want %q", got, want)
	}
}

func TestWriteRootErrorSuppressesOnlyEmptyExitError(t *testing.T) {
	var output bytes.Buffer
	writeRootError(&output, exitcode.ExitError{Code: 4})
	if output.Len() != 0 {
		t.Fatalf("empty ExitError wrote %q, want quiet suppression", output.String())
	}

	output.Reset()
	writeRootError(&output, exitcode.ExitError{Code: 1, Message: "colab exited with status 1"})
	if got, want := output.String(), "Error: colab exited with status 1\n"; got != want {
		t.Fatalf("non-empty ExitError wrote %q, want %q", got, want)
	}

	output.Reset()
	writeRootError(&output, fmt.Errorf("outer: %w", exitcode.ExitError{Code: 4}))
	if got, want := output.String(), "Error: outer: \n"; got != want {
		t.Fatalf("wrapped ExitError wrote %q, want %q", got, want)
	}

	output.Reset()
	writeRootError(&output, errors.New("plain failure"))
	if got, want := output.String(), "Error: plain failure\n"; got != want {
		t.Fatalf("plain error wrote %q, want %q", got, want)
	}
}

func TestRootHelpShowsExamplesAtBottom(t *testing.T) {
	var output bytes.Buffer
	oldOutput := rootCmd.OutOrStdout()
	rootCmd.SetOut(&output)
	t.Cleanup(func() { rootCmd.SetOut(oldOutput) })

	must.NoErr(t, rootCmd.Help(), "rootCmd.Help() error")

	help := output.String()
	examplesHeading := "Examples:\n"
	if got := strings.Count(help, examplesHeading); got != 1 {
		t.Fatalf("Examples heading count = %d, want 1\nhelp:\n%s", got, help)
	}
	if examplesAt, flagsAt := strings.Index(help, examplesHeading), strings.Index(help, "Flags:\n"); examplesAt < flagsAt {
		t.Fatalf("Examples appear before flags\nhelp:\n%s", help)
	}
	if !strings.HasSuffix(help, examplesHeading+rootExamples+"\n") {
		t.Fatalf("Examples are not the final help section\nhelp:\n%s", help)
	}
	for _, section := range []string{
		"Core Commands:\n",
		"Media Commands:\n",
		"Agents, Skills & Memory:\n",
		"Serve, Containers & Automation:\n",
		"Providers, Auth & Config:\n",
		"Diagnostics & Maintenance:\n",
	} {
		if !strings.Contains(help, section) {
			t.Fatalf("root help missing grouped section %q\nhelp:\n%s", section, help)
		}
	}
	if strings.Contains(help, "Additional Commands:\n") {
		t.Fatalf("root help has ungrouped commands:\n%s", help)
	}
}
