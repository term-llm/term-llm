package core

import "context"

const (
	SessionSearchToolName = "session_search"
	SessionReadToolName   = "session_read"
)

type recallOutputLimitKey struct{}

// ContextWithRecallOutputLimit gives an engine-owned recall call its result budget.
func ContextWithRecallOutputLimit(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, recallOutputLimitKey{}, max(0, limit))
}

// RecallOutputLimit returns the effective output limit for a recall call. Zero
// means the engine imposes no limit; the tool's own bounds still apply.
func RecallOutputLimit(ctx context.Context) int {
	limit, _ := ctx.Value(recallOutputLimitKey{}).(int)
	return limit
}
