package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestJobsTokenFromEnvironmentStaysOutOfHelp(t *testing.T) {
	oldServer, oldToken := jobsServerURL, jobsToken
	t.Cleanup(func() { jobsServerURL, jobsToken = oldServer, oldToken })
	t.Setenv("TERM_LLM_JOBS_TOKEN", "fixture-secret")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "fixture-secret"},
		{[]string{"--token", "explicit"}, "explicit"},
		{[]string{"--token="}, ""},
	} {
		cmd := &cli.Command{Use: "jobs", Run: func(*cli.Command, []string) {}}
		addJobsConnectionFlags(cmd)
		var help bytes.Buffer
		cmd.SetOut(&help)
		must.NoErr(t, cmd.Help())
		if usage := help.String(); !strings.Contains(usage, "--token") || strings.Contains(usage, "fixture-secret") {
			t.Fatalf("usage must list --token without its value:\n%s", usage)
		}
		cmd.SetArgs(tc.args)
		must.NoErr(t, cmd.Execute())
		client, err := newJobsClient()
		must.NoErr(t, err)
		if client.token != tc.want {
			t.Errorf("%q: token = %q, want %q", tc.args, client.token, tc.want)
		}
	}
}
