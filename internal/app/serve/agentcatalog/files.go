package agentcatalog

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
)

type agentFileInput struct {
	Data       *string `json:"data"`
	Executable *bool   `json:"executable"`
}

// FilesRequest addresses native sources by lookup name, never by host path.
type FilesRequest struct {
	Op      string                     `json:"op"`
	Name    string                     `json:"name"`
	Path    *string                    `json:"path"`
	Files   map[string]*agentFileInput `json:"files"`
	IfMatch map[string]*string         `json:"if_match"`
}

// Apply validates the operation before accessing the registry. Source reads
// deliberately omit preferences, runtime expansion and credential resolution.
func (req FilesRequest) Apply(cfg *config.Config) (any, error) {
	registry, err := newRegistry(cfg)
	if err != nil {
		return nil, errors.New("cannot open the agent registry")
	}
	filePath := ""
	if req.Path != nil {
		filePath = *req.Path
	}

	switch req.Op {
	case "list", "read":
		if req.Files != nil || req.IfMatch != nil {
			return nil, fmt.Errorf("%w: files and if_match require a save operation", agents.ErrInvalidAgentFile)
		}
		if req.Op == "read" {
			return registry.ReadAgentFile(req.Name, filePath)
		}
		entries, err := registry.ListAgentFiles(req.Name, filePath)
		return struct {
			Files []agents.AgentFileEntry `json:"files"`
		}{entries}, err
	case "create", "update":
		if req.Path != nil || (req.Op == "create" && req.IfMatch != nil) {
			return nil, fmt.Errorf("%w: path requires a read operation and if_match requires update", agents.ErrInvalidAgentFile)
		}
		edits, err := req.decodeEdits()
		if err != nil {
			return nil, err
		}
		if req.Op == "create" {
			return registry.CreateAgentFiles(req.Name, edits)
		}
		return registry.UpdateAgentFiles(req.Name, edits, req.IfMatch)
	default:
		return nil, fmt.Errorf("%w: op must be list, read, create or update", agents.ErrInvalidAgentFile)
	}
}

func (req FilesRequest) decodeEdits() (map[string]*agents.AgentFileEdit, error) {
	edits := make(map[string]*agents.AgentFileEdit, len(req.Files))
	for path, input := range req.Files {
		if input == nil {
			edits[path] = nil
			continue
		}
		if input.Data == nil {
			return nil, fmt.Errorf("%w: %q requires base64 data", agents.ErrInvalidAgentFile, path)
		}
		data, err := base64.StdEncoding.Strict().DecodeString(*input.Data)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid base64 data for %q", agents.ErrInvalidAgentFile, path)
		}
		edits[path] = &agents.AgentFileEdit{Data: data, Executable: input.Executable}
	}
	return edits, nil
}
