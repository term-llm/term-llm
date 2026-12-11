package agyacp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/term-llm/term-llm/internal/fileprivacy"
)

// Manifests contain only term-llm's ACP cursor, never agy's native store. They
// also fence a crash between prompt submission and the host's next DB snapshot.
func (p *Provider) restoreManifest(owner string) {
	if owner == "" || p.state.SessionID != "" || p.skipManifest {
		return
	}
	entries, err := os.ReadDir(filepath.Join(p.root, "sessions"))
	if err != nil {
		return
	}
	var selected providerState
	var newest time.Time
	for _, entry := range entries {
		if !entry.IsDir() || !validID(entry.Name()) {
			continue
		}
		path := filepath.Join(p.root, "sessions", entry.Name(), "term-llm-state.json")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var state providerState
		if json.Unmarshal(data, &state) != nil || state.Format != "acp" || state.Owner != owner || !validID(state.SessionID) || state.SessionDir != filepath.Dir(path) || state.MessagesSent < 0 {
			continue
		}
		if info.ModTime().After(newest) {
			selected = state
			newest = info.ModTime()
		}
	}
	if selected.SessionID != "" {
		p.mu.Lock()
		p.state = selected
		p.mu.Unlock()
	}
}

func writePrivate(path string, data []byte) error { return fileprivacy.WriteFileAtomic(path, data) }
