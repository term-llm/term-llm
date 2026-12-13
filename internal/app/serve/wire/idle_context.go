package wire

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// IdleContextPolicy is an optional per-send hint, not provider request data.
type IdleContextPolicy struct{ IdleHours, RetainTurns, RetainTokens int }

// ParseIdleContextPolicy treats absent or malformed hints as no policy.
func ParseIdleContextPolicy(raw json.RawMessage) *IdleContextPolicy {
	var p struct {
		IdleHours    *int `json:"idle_hours"`
		RetainTurns  *int `json:"retain_turns"`
		RetainTokens *int `json:"retain_tokens"`
	}
	if jsonv2.Unmarshal(raw, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.IdleHours == nil || p.RetainTurns == nil || p.RetainTokens == nil {
		return nil
	}
	if !inPolicyRange(*p.IdleHours, 1, 168) || !inPolicyRange(*p.RetainTurns, 0, 10) || !inPolicyRange(*p.RetainTokens, 0, 8000) {
		return nil
	}
	return &IdleContextPolicy{IdleHours: *p.IdleHours, RetainTurns: *p.RetainTurns, RetainTokens: *p.RetainTokens}
}

func inPolicyRange(value, low, high int) bool { return low <= value && value <= high }

// IdleContextHumanInput recognizes a single identified human user prompt.
func IdleContextHumanInput(input []core.Message) bool {
	return len(input) == 1 && input[0].Role == core.RoleUser && input[0].ClientMessageID != "" &&
		!core.IsGoalSteeringMessage(input[0]) && !core.IsStallGuardNudgeMessage(input[0]) &&
		!core.HasPartType(input[0].Parts, core.PartJobNotification)
}
