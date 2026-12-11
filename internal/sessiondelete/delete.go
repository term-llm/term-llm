// Package sessiondelete coordinates session deletion with best-effort cleanup
// of provider-owned native conversations, shared by CLI and terminal surfaces.
package sessiondelete

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp/agybound"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

type Store interface {
	Delete(context.Context, string) error
}

var cleanupNative = cleanAgySessions

func checkRealDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("agy store path must be a real directory: %s", path)
	}
	return true, nil
}

func cleanAgySessions(ctx context.Context, owner string) error {
	if owner == "" {
		return nil
	}
	failures := []error{agyacp.DeleteSession(ctx, owner)}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return errors.Join(failures...)
	}
	for _, root := range proxyclient.RegisteredAgyNativeRoots() {
		store, err := agybound.StoreRoot(root)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		// Reject symlinks without following them before touching or creating store dirs.
		ready := true
		for _, dir := range []string{filepath.Dir(store), store, filepath.Join(store, "sessions")} {
			exists, checkErr := checkRealDir(dir)
			if checkErr != nil {
				failures = append(failures, checkErr)
				ready = false
				break
			}
			if !exists {
				ready = false
				break
			}
		}
		if !ready {
			continue
		}
		route, err := agybound.New(root)
		if err == nil {
			err = agyacp.DeleteSessionWithRoute(ctx, owner, route)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// Delete never prevents deleting term-llm history just because a companion CLI
// is missing, its conversation is already gone, or native cleanup is unavailable.
func Delete(ctx context.Context, store Store, id string) error {
	if err := cleanupNative(ctx, id); err != nil {
		runtimeoutput.Warn("could not clean native conversation while deleting session", "error", err)
	}
	return store.Delete(ctx, id)
}
