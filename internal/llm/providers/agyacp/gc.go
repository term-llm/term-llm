package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

const ownerlessRetention = 24 * time.Hour

var ownerlessGC = struct {
	sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

func (p *Provider) gcOwnerless(ctx context.Context) {
	if p.ephemeral {
		return
	}
	now := p.timers.Now()
	ownerlessGC.Lock()
	last, ran := ownerlessGC.last[p.root]
	if ran && now.Sub(last) < time.Hour {
		ownerlessGC.Unlock()
		return
	}
	ownerlessGC.last[p.root] = now
	ownerlessGC.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	entries, err := os.ReadDir(filepath.Join(p.root, "sessions"))
	if err != nil {
		return
	}
	cutoff := now.Add(-ownerlessRetention)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || !validID(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		path := filepath.Join(p.root, "sessions", entry.Name())
		data, err := os.ReadFile(filepath.Join(path, "term-llm-state.json"))
		var state providerState
		if err != nil && !os.IsNotExist(err) {
			continue
		}
		if err == nil && json.Unmarshal(data, &state) != nil {
			continue
		}
		if state.Owner != "" {
			continue
		}
		if err := p.removeSessionDirWithPolicy(ctx, path, state.SessionID, p.route != nil); err != nil && !errors.Is(err, filelock.ErrContended) {
			runtimeoutput.Warn("could not collect ownerless agy profile", "error", err)
		}
	}
}
func legacyCacheExists() bool {
	root := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if root == "" {
		var err error
		root, err = os.UserCacheDir()
		if err != nil {
			return false
		}
	}
	info, err := os.Stat(filepath.Join(root, "term-llm", "agy-bin"))
	return err == nil && info.IsDir()
}
