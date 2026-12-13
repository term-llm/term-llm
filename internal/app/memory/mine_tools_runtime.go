package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	memorydb "github.com/term-llm/term-llm/internal/memory"
)

type memoryExtractionResult struct {
	Created       int
	Updated       int
	Skipped       int
	Rejected      int
	DetectorIDs   []string
	AffectedPaths []string
	affectedIDs   map[string]string
	FinalText     string
}

// rejectionSummary is safe for owner output: IDs originate in the detector
// registry (or numbered custom rules), not model-proposed paths or content.
func (r memoryExtractionResult) rejectionSummary() string {
	if len(r.DetectorIDs) == 0 {
		return fmt.Sprint(r.Rejected)
	}
	return fmt.Sprintf("%d (%s)", r.Rejected, strings.Join(r.DetectorIDs, ", "))
}

type memoryExtractionCollector struct {
	mu          sync.Mutex
	created     int
	updated     int
	skipped     int
	affectedIDs map[string]string
	rejected    int
	pending     map[string]bool
	detectors   map[string]struct{}
}

func newMemoryExtractionCollector() *memoryExtractionCollector {
	return &memoryExtractionCollector{affectedIDs: map[string]string{}, pending: map[string]bool{}}
}

func writeKey(p string) string {
	return path.Clean(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
}
func (c *memoryExtractionCollector) noteFailure(p string, err error) {
	// Ordinary model-correctable tool errors are not rejected evidence.
	if c == nil || !errors.Is(err, errMemorySafety) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = map[string]bool{}
	}
	c.pending[writeKey(p)] = true
	c.rejected++
	var rejection *memoryDetectorRejection
	if errors.As(err, &rejection) {
		if c.detectors == nil {
			c.detectors = map[string]struct{}{}
		}
		for _, id := range rejection.detectors {
			c.detectors[id] = struct{}{}
		}
	}
}
func (c *memoryExtractionCollector) pendingError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %d unresolved write(s); batch cursor retained; retry a corrected write to the same path", errMemorySafety, len(c.pending))
}

func (c *memoryExtractionCollector) noteCreated(path, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, writeKey(path))
	c.created++
	c.affectedIDs[path] = id
}

func (c *memoryExtractionCollector) noteUpdated(path, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, writeKey(path))
	c.updated++
	c.affectedIDs[path] = id
}

// An exact already-stored correction is an accepted examined no-op, not a
// missing fragment or a fictitious update. Still attribute the inspected range.
func (c *memoryExtractionCollector) noteUnchanged(p, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, writeKey(p))
	c.skipped++
	c.affectedIDs[p] = id
}

func (c *memoryExtractionCollector) noteSkipped() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.skipped++
}

func (c *memoryExtractionCollector) result(finalText string) memoryExtractionResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := memoryExtractionResult{
		DetectorIDs:   slices.Sorted(maps.Keys(c.detectors)),
		Created:       c.created,
		Updated:       c.updated,
		Skipped:       c.skipped,
		Rejected:      c.rejected,
		AffectedPaths: slices.Sorted(maps.Keys(c.affectedIDs)),
		affectedIDs:   maps.Clone(c.affectedIDs),
		FinalText:     strings.TrimSpace(finalText),
	}
	if res.Created == 0 && res.Updated == 0 && res.Skipped == 0 && len(c.pending) == 0 {
		res.Skipped = 1
	}
	return res
}

type memoryCreateFragmentTool struct {
	store      *memorydb.Store
	agent      string
	dryRun     bool
	collector  *memoryExtractionCollector
	protection *memoryProtection
}

func (t *memoryCreateFragmentTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "memory_create_fragment",
		Description: "Create a new durable memory fragment. Use this only when memory does not already exist under a suitable path.",
		Schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":    map[string]interface{}{"type": "string", "description": "Relative fragment path"},
				"content": map[string]interface{}{"type": "string", "description": "Full fragment markdown/text content"},
				"reason":  map[string]interface{}{"type": "string", "description": "Why this new fragment is warranted"},
			},
			"required":             []string{"path", "content"},
			"additionalProperties": false,
		},
	}
}

func (t *memoryCreateFragmentTool) Preview(args json.RawMessage) string {
	var payload struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &payload)
	return strings.TrimSpace(payload.Path)
}

func (t *memoryCreateFragmentTool) Execute(ctx context.Context, args json.RawMessage) (out core.ToolOutput, err error) {
	var payload struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Reason  string `json:"reason"`
	}
	defer func() {
		if err != nil {
			t.collector.noteFailure(payload.Path, err)
		}
	}()

	if err := json.Unmarshal(args, &payload); err != nil {
		return core.ToolOutput{}, fmt.Errorf("parse memory_create_fragment args: %w", err)
	}
	fragPath, err := validateFragmentPath(payload.Path)
	if err != nil {
		return core.ToolOutput{}, err
	}
	content := strings.TrimSpace(payload.Content)
	if err := validateFragmentContent(content); err != nil {
		return core.ToolOutput{}, err
	}
	if protectionOrDefault(t.protection).excluded(fragPath) {
		t.collector.noteSkipped()
		return core.TextOutput("skipped: path excluded by owner memory.exclude_paths; do not relocate excluded material"), nil
	}
	if err := protectionOrDefault(t.protection).fragment(payload.Path, payload.Content); err != nil {
		return core.ToolOutput{}, err
	}
	f := &memorydb.Fragment{Agent: t.agent, Path: fragPath, Content: content, Source: memorydb.DefaultSourceMine}
	if !t.dryRun {
		if err := t.store.CreateFragment(ctx, f); err != nil {
			return core.ToolOutput{}, err
		}
	}
	t.collector.noteCreated(fragPath, f.ID)
	return core.TextOutput(fmt.Sprintf("created %s", protectionOrDefault(t.protection).sanitize(fragPath))), nil
}

type memoryUpdateFragmentTool struct {
	store      *memorydb.Store
	agent      string
	dryRun     bool
	collector  *memoryExtractionCollector
	protection *memoryProtection
}

func (t *memoryUpdateFragmentTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "memory_update_fragment",
		Description: "Update an existing durable memory fragment after inspecting it. Use this when the memory already exists and should be revised or expanded.",
		Schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":    map[string]interface{}{"type": "string", "description": "Relative fragment path"},
				"content": map[string]interface{}{"type": "string", "description": "Replacement fragment content"},
				"reason":  map[string]interface{}{"type": "string", "description": "Why this fragment should be updated"},
			},
			"required":             []string{"path", "content"},
			"additionalProperties": false,
		},
	}
}

func (t *memoryUpdateFragmentTool) Preview(args json.RawMessage) string {
	var payload struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &payload)
	return strings.TrimSpace(payload.Path)
}

func (t *memoryUpdateFragmentTool) Execute(ctx context.Context, args json.RawMessage) (out core.ToolOutput, err error) {
	var payload struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Reason  string `json:"reason"`
	}
	defer func() {
		if err != nil {
			t.collector.noteFailure(payload.Path, err)
		}
	}()

	if err := json.Unmarshal(args, &payload); err != nil {
		return core.ToolOutput{}, fmt.Errorf("parse memory_update_fragment args: %w", err)
	}
	fragPath, err := validateFragmentPath(payload.Path)
	if err != nil {
		return core.ToolOutput{}, err
	}
	content := strings.TrimSpace(payload.Content)
	if err := validateFragmentContent(content); err != nil {
		return core.ToolOutput{}, err
	}
	if protectionOrDefault(t.protection).excluded(fragPath) {
		t.collector.noteSkipped()
		return core.TextOutput("skipped: path excluded by owner memory.exclude_paths; do not relocate excluded material"), nil
	}
	if err := protectionOrDefault(t.protection).fragment(payload.Path, payload.Content); err != nil {
		return core.ToolOutput{}, err
	}
	var id string
	if !t.dryRun {
		var updated bool
		id, updated, err = t.store.UpdateFragmentWithID(ctx, t.agent, fragPath, content)
		if err != nil {
			return core.ToolOutput{}, err
		}
		if id == "" {
			return core.ToolOutput{}, fmt.Errorf("fragment %s does not exist", fragPath)
		}
		if !updated {
			t.collector.noteUnchanged(fragPath, id)
			return core.TextOutput(fmt.Sprintf("unchanged %s; corrected proposal already matches stored content", protectionOrDefault(t.protection).sanitize(fragPath))), nil
		}
	}
	t.collector.noteUpdated(fragPath, id)
	return core.TextOutput(fmt.Sprintf("updated %s", protectionOrDefault(t.protection).sanitize(fragPath))), nil
}

func registerMemoryExtractionTools(engine *engine.Engine, store *memorydb.Store, agent string, collector *memoryExtractionCollector, readBytes int, dryRun bool, protection *memoryProtection) ([]core.ToolSpec, func()) {
	tools := []core.Tool{
		&memorySearchFragmentsTool{store: store, agent: agent, readBytes: readBytes, protection: protection},
		&memoryListFragmentsTool{store: store, agent: agent, protection: protection},
		&memoryGetFragmentTool{store: store, agent: agent, readBytes: readBytes, protection: protection},
		&memoryCreateFragmentTool{store: store, agent: agent, dryRun: dryRun, collector: collector, protection: protection},
		&memoryUpdateFragmentTool{store: store, agent: agent, dryRun: dryRun, collector: collector, protection: protection},
	}
	specs := make([]core.ToolSpec, 0, len(tools))
	for _, tool := range tools {
		engine.RegisterTool(tool)
		specs = append(specs, tool.Spec())
	}
	cleanup := func() {
		for _, tool := range tools {
			engine.UnregisterTool(tool.Spec().Name)
		}
	}
	return specs, cleanup
}
