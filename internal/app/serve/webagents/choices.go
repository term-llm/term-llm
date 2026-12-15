package webagents

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
)

// Choices caches the Web picker's selectable keys and draft capabilities. The
// values are immutable once published; request handlers never scan the disk.
type Choices struct {
	mu      sync.Mutex
	current atomic.Pointer[ChoiceSnapshot]
}

type ChoiceSnapshot struct {
	Names            []string
	ApprovalActions  map[string]bool
	AllowProjectChat bool
}

func (c *Choices) Load() *ChoiceSnapshot { return c.current.Load() }

// Initialize publishes the startup snapshot before handling any requests.
func (c *Choices) Initialize(names []string, cfg *config.Config, toolsFlag string, toolsSet bool) {
	c.current.Store(&ChoiceSnapshot{
		Names:           append([]string{}, names...),
		ApprovalActions: DraftApprovalActions(cfg, toolsFlag, toolsSet),
		// Only an explicit --tools all opts into agentless project chats.
		AllowProjectChat: toolsSet && strings.TrimSpace(toolsFlag) == "all",
	})
}

// Refresh serializes discovery and publication across concurrent saves. An
// older refresh therefore cannot overwrite data from a later discovery.
func (c *Choices) Refresh(cfg *config.Config, toolsFlag string, toolsSet bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	names, err := runtime.ListAgentNames(cfg)
	if err != nil {
		return err
	}
	c.Initialize(names, cfg, toolsFlag, toolsSet)
	return nil
}
