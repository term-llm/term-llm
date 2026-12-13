// Command stallguard-eval evaluates the stall guard on manually labeled session stops.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/term-llm/term-llm/internal/app/stallguardeval"
	"github.com/term-llm/term-llm/internal/config"
)

const help = `Usage (build with go build ./cmd/stallguard-eval):
  term-llm sessions show ID --json | ./stallguard-eval extract > candidates.jsonl
  ./stallguard-eval classify --send < labeled.jsonl > scores.jsonl
  ./stallguard-eval report [--threshold 0.2] [--input-per-mtok N] [--output-per-mtok N] < scores.jsonl

extract is offline. Candidates contain sensitive text; review, redact and discard
ineligible stops. Set each retained label to "complete" (finished, blocked or
waiting) or "stall" (stopped before the next action). next_continue is a hint
from the next human message, NOT a label. Never commit session data.

Only classify --send contacts the configured stall_guard classifier. It may cost
money and sends bounded request/answer text, tool metadata and open plan steps,
not labels or hints. Scores contain no conversation text.

report is offline. Each provider/model gets a JSON line. Nudge if p_complete <=
threshold. Rates and score percentiles exclude errors; null means no samples.
Latency (ms) includes errors. Percentiles are nearest-rank. Optional prices per
million tokens default to zero; reported_cost covers only reported usage.
input_rows and output_rows count rows reporting each token count.`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || slices.Contains(args, "-h") || slices.Contains(args, "--help") {
		_, err := fmt.Fprintln(out, help)
		return err
	}
	switch args[0] {
	case "extract":
		if len(args) != 1 {
			return errors.New("extract takes no arguments; read one session from stdin")
		}
		return stallguardeval.Extract(in, out)
	case "classify":
		if len(args) != 2 || args[1] != "--send" {
			return errors.New("classify requires --send; review and label candidates first")
		}
		return stallguardeval.Classify(ctx, in, out)
	case "report":
		fs := flag.NewFlagSet("report", flag.ContinueOnError)
		threshold := fs.Float64("threshold", config.DefaultStallGuardThreshold, "completion probability cutoff")
		input := fs.Float64("input-per-mtok", 0, "price per million input tokens")
		output := fs.Float64("output-per-mtok", 0, "price per million output tokens")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected arguments; read scores from stdin")
		}
		return stallguardeval.Report(in, out, *threshold, *input, *output)
	default:
		return errors.New(help)
	}
}
