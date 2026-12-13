package stallguardeval

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
)

// Report emits one JSON object per stopping provider/model in encounter order.
// Errors consume time and potentially tokens, but have no classifier score.
func Report(in io.Reader, out io.Writer, threshold, inputRate, outputRate float64) error {
	if !(threshold >= 0 && threshold <= 1) || !(inputRate >= 0 && outputRate >= 0) || math.IsInf(inputRate+outputRate, 0) {
		return errors.New("expected threshold in [0,1] and finite nonnegative token rates")
	}
	rows, err := readRows[score](in)
	if err != nil {
		return err
	}
	var order []source
	groups := make(map[source][]score)
	for i, row := range rows {
		p := row.Probability
		if (row.Label != "complete" && row.Label != "stall") || (p == nil) != (row.Failure != "") ||
			(p != nil && (*p < 0 || *p > 1)) || row.LatencyMS < 0 {
			return fmt.Errorf("row %d: expected a label and either p_complete in [0,1] or an error, with nonnegative latency", i+1)
		}
		if groups[row.source] == nil {
			order = append(order, row.source)
		}
		groups[row.source] = append(groups[row.source], row)
	}
	enc := json.NewEncoder(out)
	for _, key := range order {
		if err := enc.Encode(summarize(groups[key], threshold, inputRate, outputRate)); err != nil {
			return err
		}
	}
	return nil
}

func summarize(rows []score, threshold, inputRate, outputRate float64) map[string]any {
	var complete, stall, latency []float64
	var falseNudges, missed, input, output, inputRows, outputRows int
	for _, row := range rows {
		latency = append(latency, row.LatencyMS)
		if n := row.Usage.InputTokens; n != nil {
			input += *n
			inputRows++
		}
		if n := row.Usage.OutputTokens; n != nil {
			output += *n
			outputRows++
		}
		if row.Failure != "" {
			continue
		}
		p := *row.Probability
		if row.Label == "complete" {
			complete = append(complete, p)
			if p <= threshold {
				falseNudges++
			}
		} else {
			stall = append(stall, p)
			if p > threshold {
				missed++
			}
		}
	}
	report := map[string]any{
		"provider": rows[0].Provider, "model": rows[0].Model, "threshold": threshold,
		"rows": len(rows), "errors": len(rows) - len(complete) - len(stall),
		"complete": distribution(complete), "stall": distribution(stall),
		"false_nudges": falseNudges, "false_nudge_rate": rate(falseNudges, len(complete)),
		"missed_stalls": missed, "missed_stall_rate": rate(missed, len(stall)),
		"latency_ms":   distribution(latency),
		"input_tokens": input, "input_rows": inputRows, "output_tokens": output, "output_rows": outputRows,
	}
	if inputRate+outputRate > 0 && inputRows+outputRows > 0 {
		report["reported_cost"] = (float64(input)*inputRate + float64(output)*outputRate) / 1e6
	}
	return report
}

func rate(n, total int) any {
	if total == 0 {
		return nil
	}
	return float64(n) / float64(total)
}

func distribution(values []float64) map[string]any {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	percentile := func(p int) float64 { return values[(len(values)*p-1)/100] }
	return map[string]any{"n": len(values), "p05": percentile(5), "p50": percentile(50), "p95": percentile(95)}
}
