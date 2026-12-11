package agyacp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type configChoice struct {
	Value   string         `json:"value"`
	Options []configChoice `json:"options"`
}
type configOption struct {
	ID      string         `json:"id"`
	Current string         `json:"currentValue"`
	Options []configChoice `json:"options"`
}

func (proc *process) setConfigOptions(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var options []configOption
	if json.Unmarshal(raw, &options) != nil {
		return
	}
	if proc.options == nil {
		proc.options = map[string]configOption{}
	}
	for _, option := range options {
		proc.options[option.ID] = option
	}
}
func hasChoice(choices []configChoice, value string) bool {
	for _, choice := range choices {
		if choice.Value == value || hasChoice(choice.Options, value) {
			return true
		}
	}
	return false
}
func (p *Provider) configure(ctx context.Context, proc *process, model, effort string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	watchdog := context.AfterFunc(ctx, func() { _ = proc.stdin.Close(); _ = proc.owned.Close() })
	defer watchdog()
	base, suffix := parseEffort(model)
	if effort == "" {
		effort = suffix
	}
	selected := base
	encoded := false
	if option, ok := proc.options["model"]; ok && model != "" {
		switch {
		case hasChoice(option.Options, base):
			selected = base
		case effort != "" && hasChoice(option.Options, base+"-"+effort):
			selected = base + "-" + effort
			encoded = true
		case hasChoice(option.Options, model):
			selected = model
			encoded = suffix != ""
		default:
			return fmt.Errorf("agy ACP model %q is not advertised", model)
		}
	}
	if selected != "" {
		if err := p.setOption(ctx, proc, "model", selected); err != nil {
			return err
		}
	}
	if effort != "" && effort != "default" && effort != "auto" && !encoded {
		return p.setOption(ctx, proc, "thought_level", effort)
	}
	return nil
}
func (p *Provider) setOption(ctx context.Context, proc *process, id, value string) error {
	option, known := proc.options[id]
	if known {
		if option.Current == value {
			return nil
		}
		if !hasChoice(option.Options, value) {
			return fmt.Errorf("agy ACP option %s does not advertise %q", id, value)
		}
	}
	var response struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if err := proc.conn.Call(ctx, "session/set_config_option", map[string]string{"sessionId": p.state.SessionID, "configId": id, "value": value}, &response); err != nil {
		return err
	}
	proc.setConfigOptions(response.ConfigOptions)
	if known {
		updated := proc.options[id]
		updated.Current = value
		proc.options[id] = updated
	}
	return nil
}
