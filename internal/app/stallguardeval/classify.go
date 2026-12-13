package stallguardeval

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/classify/backends"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/stallguard/configured"
)

// Keep this an allowlist: no prompts, steps, tool names, hints or session IDs.
type score struct {
	source
	Row         int            `json:"row"`
	Label       string         `json:"label"`
	Probability *float64       `json:"p_complete,omitempty"`
	Failure     string         `json:"error,omitempty"`
	LatencyMS   float64        `json:"latency_ms"`
	Usage       classify.Usage `json:"usage"`
}

func readRows[T any](in io.Reader) ([]T, error) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 16<<20)
	var rows []T
	for scanner.Scan() {
		var row T
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return nil, fmt.Errorf("row %d: %w", len(rows)+1, err)
		}
		rows = append(rows, row)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("expected labeled JSONL on stdin")
	}
	return rows, nil
}

// Classify is the only online operation. Validate the entire batch before
// resolving configuration or sending any evidence to the classifier.
func Classify(ctx context.Context, in io.Reader, out io.Writer) error {
	rows, err := readRows[candidate](in)
	if err != nil {
		return err
	}
	for i, row := range rows {
		if row.Label != "complete" && row.Label != "stall" {
			return fmt.Errorf("row %d: set label to complete or stall", i+1)
		}
		if row.Tools < 1 || !engine.StallGuardAmbiguous(row.FinalText) {
			return fmt.Errorf("row %d: expected an ambiguous stop after tool work", i+1)
		}
	}
	cfg, err := config.LoadWithoutCredentials()
	if err != nil {
		return fmt.Errorf("load classifier settings: %w", err)
	}
	gate := configured.New(cfg, backends.New)
	if gate == nil {
		return errors.New("no configured stall guard classifier; check stall_guard.provider and classify credentials")
	}
	return scoreRows(ctx, rows, out, gate.Score)
}

type scoreFunc func(context.Context, engine.StopReview) (float64, classify.Usage, string)

func scoreRows(ctx context.Context, rows []candidate, out io.Writer, classifyStop scoreFunc) error {
	enc := json.NewEncoder(out)
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		review := engine.StopReview{UserRequest: row.UserRequest, FinalText: row.FinalText, ToolsThisRun: row.Tools,
			LastToolName: row.LastTool, LastToolError: row.LastError, OpenPlanSteps: row.OpenSteps}
		start := time.Now()
		p, usage, failure := classifyStop(ctx, review)
		s := score{source: row.source, Row: i + 1, Label: row.Label, Failure: failure, Usage: usage,
			LatencyMS: float64(time.Since(start)) / float64(time.Millisecond)}
		if failure == "" {
			s.Probability = &p
		}
		if err := enc.Encode(s); err != nil {
			return err
		}
	}
	return ctx.Err()
}
