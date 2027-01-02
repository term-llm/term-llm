package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestServeWidgetsAreOptOut(t *testing.T) {
	disableFlag := serveCmd.Flags().Lookup("disable-widgets")
	if disableFlag == nil {
		t.Fatal("serve --disable-widgets flag is not registered")
	}
	if disableFlag.DefValue != "false" {
		t.Fatalf("serve --disable-widgets default = %q, want false", disableFlag.DefValue)
	}

	enableFlag := serveCmd.Flags().Lookup("enable-widgets")
	if enableFlag == nil {
		t.Fatal("serve --enable-widgets compatibility flag is not registered")
	}
	if enableFlag.DefValue != "false" {
		t.Fatalf("serve --enable-widgets default = %q, want false", enableFlag.DefValue)
	}
}

func TestDeprecatedEnableWidgetsWarning(t *testing.T) {
	cmd := &cli.Command{}
	cmd.Flags().Bool("enable-widgets", false, "")
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	warnDeprecatedEnableWidgets(cmd.Flags().Changed("enable-widgets"), &stderr)
	if stderr.Len() != 0 {
		t.Fatalf("stderr without flag = %q, want empty", stderr.String())
	}

	must.NoErr(t, cmd.Flags().Set("enable-widgets", "true"))
	warnDeprecatedEnableWidgets(cmd.Flags().Changed("enable-widgets"), &stderr)

	warning := stderr.String()
	for _, want := range []string{"--enable-widgets is deprecated", "has no effect", "--disable-widgets"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("stderr = %q, want it to contain %q", warning, want)
		}
	}
}
