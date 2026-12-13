package stallguardeval

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/session"
)

type source struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type candidate struct {
	source
	Sequence     int      `json:"sequence"`
	Label        string   `json:"label"`
	NextContinue bool     `json:"next_continue"`
	UserRequest  string   `json:"user_request"`
	FinalText    string   `json:"final_text"`
	Tools        int      `json:"tools_this_run"`
	LastTool     string   `json:"last_tool_name"`
	LastError    bool     `json:"last_tool_error"`
	OpenSteps    []string `json:"open_plan_steps,omitempty"`
}

// Extract reads one sessions show --json export. The transcript cannot prove
// runtime eligibility (e.g. cancellation); each stop needs human review.
func Extract(in io.Reader, out io.Writer) error {
	var data struct {
		Session  *session.Session  `json:"session"`
		Messages []session.Message `json:"messages"`
	}
	dec := json.NewDecoder(in)
	if err := dec.Decode(&data); err != nil {
		return fmt.Errorf("decode session: %w", err)
	}
	if data.Session == nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected one sessions show --json export")
	}
	history := make([]core.Message, len(data.Messages))
	for i, row := range data.Messages {
		history[i] = row.ToLLMMessage()
		// ToLLMMessage strips job and goal markers needed by StallGuardPrompt.
		if row.Role == core.RoleUser && len(row.Parts) > 0 {
			history[i].Parts = row.Parts
		} else if len(row.Parts) == 0 && row.TextContent != "" {
			history[i].Parts = []core.Part{{Type: core.PartText, Text: row.TextContent}}
		}
	}
	stops := findStops(data.Session, history)
	enc := json.NewEncoder(out)
	var run candidate
	var eligible bool
	for i, msg := range history {
		if prompt, human := engine.StallGuardPrompt(msg); human {
			run = candidate{UserRequest: prompt}
			eligible = false
		}
		if core.IsStallGuardNudgeMessage(msg) {
			eligible = false
		}
		for _, part := range msg.Parts {
			if r := part.ToolResult; part.Type == core.PartToolResult && r != nil {
				run.Tools++
				run.LastTool, run.LastError, eligible = r.Name, r.IsError, true
			}
		}
		stop, ok := stops[i]
		if !eligible || !ok {
			continue
		}
		stop.Sequence = data.Messages[i].Sequence
		stop.UserRequest, stop.Tools = run.UserRequest, run.Tools
		stop.LastTool, stop.LastError = run.LastTool, run.LastError
		snapshot, _ := plan.LatestSuccessfulSnapshot(history[:i])
		for _, step := range snapshot.Plan {
			if step.Status != plan.StatusCompleted {
				stop.OpenSteps = append(stop.OpenSteps, step.Step)
			}
		}
		if err := enc.Encode(stop); err != nil {
			return err
		}
	}
	return nil
}

// Work backwards from the session's last model to attach the next human
// hint and skip intermediate assistant segments followed by further work.
func findStops(s *session.Session, history []core.Message) map[int]candidate {
	model := source{cmp.Or(s.ProviderKey, s.Provider), s.Model}
	stops := make(map[int]candidate)
	boundary, hint := true, false
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		switch msg.Role {
		case core.RoleEvent:
			if swap, ok := core.ParseModelSwapMarker(msg); ok {
				model = source{swap.FromProvider, swap.FromModel}
			}
		case core.RoleUser:
			boundary = true
			if text, ok := engine.StallGuardPrompt(msg); ok {
				hint = strings.EqualFold(strings.Trim(strings.TrimSpace(text), ".!"), "continue")
			}
		case core.RoleTool:
			boundary = false
		case core.RoleAssistant:
			if boundary && !core.HasPartType(msg.Parts, core.PartToolCall) {
				if text := core.MessageText(msg); engine.StallGuardAmbiguous(text) {
					stops[i] = candidate{source: model, NextContinue: hint, FinalText: text}
				}
			}
			boundary = false
		}
	}
	return stops
}
