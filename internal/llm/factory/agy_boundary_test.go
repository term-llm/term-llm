package factory

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/cliwire"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
)

func TestACPRefusesWireAuditNotRegisteredRoutes(t *testing.T) {
	names := agyacp.RefusedRouteEnvironmentNames()
	if !slices.Contains(names, cliwire.TraceRootEnv) || slices.Contains(names, "TERM_LLM_AGY_PROXY_ROOT") {
		t.Fatalf("refused env: %v", names)
	}
}
