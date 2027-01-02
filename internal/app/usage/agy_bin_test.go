package usage

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/providerusage"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func runAgyBinUsage(parent context.Context, out io.Writer, jsonOutput bool) error {
	return runAgyBinUsageFor(parent, nil, proxyclient.AgyNativeKind, out, jsonOutput)
}

const agyUsageFixture = `{
  "conversation_id":"",
  "status":"SUCCESS",
  "response":"Gemini Models\tWeekly Limit Remaining\t75%\t2026-09-01T00:00:00Z\n",
  "num_turns":0,
  "usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},
  "command":{"name":"usage","data":{
    "description":"Within each group, models share limits.",
    "groups":[
      {"name":"Gemini Models","description":"Gemini Flash, Gemini Pro","buckets":[
        {"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.75,"reset_time":"2026-09-01T00:00:00Z"},
        {"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.6,"reset_time":"2026-08-17T14:00:00Z"}
      ]},
      {"name":"Claude and GPT models","buckets":[
        {"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"2026-09-02T00:00:00Z"},
        {"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"2026-08-17T16:00:00Z"}
      ]}
    ]
  }}
}`

func TestParseAgyBinUsageOutput(t *testing.T) {
	raw, report, err := parseAgyBinUsageOutput([]byte(agyUsageFixture))
	must.NoErr(t, err, "parseAgyBinUsageOutput")
	if !bytes.Contains(raw, []byte(`"gemini-weekly"`)) {
		t.Fatalf("raw data = %s", raw)
	}
	if len(report.Groups) != 2 || len(report.Groups[0].Buckets) != 2 {
		t.Fatalf("report groups = %#v", report.Groups)
	}
	if got := *report.Groups[0].Buckets[1].RemainingFraction; got != 0.6 {
		t.Fatalf("remaining fraction = %v", got)
	}
}

func TestParseAgyBinUsageOutputRequiresZeroTokenCommand(t *testing.T) {
	for _, test := range []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "agent turn",
			output: `{"status":"SUCCESS","num_turns":1,"usage":{"total_tokens":3},"command":{"name":"usage","data":{"groups":[{"name":"Gemini"}]}}}`,
			want:   "agent turn",
		},
		{
			name:   "persisted conversation",
			output: `{"conversation_id":"unexpected","status":"SUCCESS","num_turns":0,"usage":{},"command":{"name":"usage","data":{"groups":[{"name":"Gemini"}]}}}`,
			want:   "persisted an agent turn",
		},
		{
			name:   "missing command",
			output: `{"status":"SUCCESS","num_turns":0,"usage":{}}`,
			want:   "structured usage data",
		},
		{
			name:   "failed command",
			output: `{"status":"ERROR","response":"not logged in"}`,
			want:   "not logged in",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := parseAgyBinUsageOutput([]byte(test.output))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestWriteAgyBinUsage(t *testing.T) {
	_, report, err := parseAgyBinUsageOutput([]byte(agyUsageFixture))
	must.NoErr(t, err)
	var out bytes.Buffer
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	must.NoErr(t, writeAgyBinUsageWithSource(&out, report, now, providerusage.FormatOptions{ASCII: true}, "Live from agy"), "writeAgyBinUsageWithSource")
	for _, want := range []string{
		"Antigravity", "Live from agy", "Gemini Models", "5 hour window", "40% used",
		"Resets in 2h", "1 week window", "25% used", "Claude and GPT models", "0% used",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestNormalizeAgyBinUsageRejectsMalformedReset(t *testing.T) {
	remaining := 0.5
	_, err := normalizeAgyBinUsage(agyBinUsageReport{Groups: []agyBinUsageGroup{{
		Name: "Gemini",
		Buckets: []agyBinUsageBucket{{
			ID: "gemini-weekly", Window: "weekly", RemainingFraction: &remaining, ResetTime: "tomorrow",
		}},
	}}})
	if err == nil || !strings.Contains(err.Error(), "reset time") {
		t.Fatalf("error = %v", err)
	}
}

func TestRunAgyBinUsageJSON(t *testing.T) {
	stubUsageConfig(t, &config.Config{})
	stubOfficialUsage(t)
	var out bytes.Buffer
	must.NoErr(t, runAgyBinUsage(context.Background(), &out, true), "runAgyBinUsage")
	if !strings.Contains(out.String(), `"groups": [`) || strings.Contains(out.String(), `"num_turns"`) {
		t.Fatalf("unexpected JSON output:\n%s", out.String())
	}
}

func TestValidateAgyBinUsageFlags(t *testing.T) {
	command := &cli.Command{}
	command.Flags().String("provider", "", "")
	command.Flags().Bool("json", false, "")
	command.Flags().String("since", "", "")
	must.NoErr(t, command.Flags().Set("provider", "agy-bin"))
	must.NoErr(t, command.Flags().Set("json", "true"))
	must.NoErr(t, validateAgyBinUsageFlags(command), "provider and JSON flags should be valid")
	must.NoErr(t, command.Flags().Set("since", "20260801"))
	if err := validateAgyBinUsageFlags(command); err == nil || !strings.Contains(err.Error(), "--since") {
		t.Fatalf("error = %v", err)
	}
}
