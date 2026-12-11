package agybound

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

// Route is scoped to one registered root and caller. Helpers share the route,
// but each process gets fresh discovery metadata and a freshly seeded alias.
type Route struct {
	bindingRoot, root string
	probeMu           sync.Mutex
	mu                sync.Mutex
	binary            string // resolved and version-checked once before first use
	token             string
	proxyURL          string
}

func New(bindingRoot string) (*Route, error) {
	b, err := proxyclient.ResolveAgyNativeBinding(bindingRoot)
	if err != nil {
		return nil, err
	}
	dir, err := proxyclient.AgyNativeStateDir(b.Root, b.Token)
	if err != nil {
		return nil, err
	}
	root, err := proxyclient.AgyNativeACPRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Route{bindingRoot: b.Root, root: root, token: b.Token}, nil
}

// StoreRoot returns the ACP store path New would use for a registered binding
// without creating it or contacting the proxy, so completion can read its
// route-and-caller scoped model cache.
func StoreRoot(bindingRoot string) (string, error) {
	b, err := proxyclient.ResolveAgyNativeBinding(bindingRoot)
	if err != nil {
		return "", err
	}
	dir, err := proxyclient.AgyNativeStateDir(b.Root, b.Token)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "acp"), nil
}

func (r *Route) Root() string { return r.root }

func (r *Route) Redact(text string) string {
	if r == nil {
		return text
	}
	r.mu.Lock()
	token, proxyURL := r.token, r.proxyURL
	r.mu.Unlock()
	return proxyclient.RedactAgyProxyText(text, token, proxyURL)
}

func (r *Route) Prepare(ctx context.Context, args []string) (string, []string, []string, error) {
	home := filepath.Join(r.root, "home")
	binary, err := r.checkedBinary(ctx, home)
	if err != nil {
		return "", nil, nil, err
	}
	upstream, err := r.upstream(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	env := workerEnv(home, upstream)
	// Atomic replacement, never removal: concurrent ACP processes share app data.
	if err := upstream.SeedSharedIdentity(home); err != nil {
		return "", nil, nil, err
	}
	command, argv, err := upstream.WorkerInvocation(binary, args)
	return command, argv, env, err
}

func workerEnv(home string, upstream proxyclient.AgyNativeProxy) []string {
	env := proxyclient.AgyNativeEnvironment(os.Environ(), home, upstream)
	if runtime.GOOS == "darwin" {
		env = append(env, "SSH_CLIENT=term-llm-private-home")
	}
	return env
}

func (r *Route) upstream(ctx context.Context) (proxyclient.AgyNativeProxy, error) {
	b, err := proxyclient.ResolveAgyNativeBinding(r.bindingRoot)
	if err != nil {
		return proxyclient.AgyNativeProxy{}, err
	}
	dir, err := proxyclient.AgyNativeStateDir(b.Root, b.Token)
	if err != nil {
		return proxyclient.AgyNativeProxy{}, err
	}
	if dir != filepath.Dir(r.root) {
		return proxyclient.AgyNativeProxy{}, errors.New("Antigravity proxy binding state changed; recreate the provider (no direct fallback)")
	}
	upstream, err := proxyclient.PrepareAgyNativeProxy(ctx, b.Root, b.Token, dir)
	if err != nil {
		return proxyclient.AgyNativeProxy{}, err
	}
	if !upstream.HasSharedIdentity() {
		return proxyclient.AgyNativeProxy{}, errors.New("Antigravity proxy has no shared identity; ask the proxy operator to enroll with `term-llm proxy run agy -- acp --login` (no direct fallback)")
	}
	trusted, err := upstream.WithSystemTrust()
	if err != nil {
		return proxyclient.AgyNativeProxy{}, err
	}
	r.mu.Lock()
	r.token = b.Token
	r.proxyURL = trusted.ProxyURL
	r.mu.Unlock()
	return trusted, nil
}

func (r *Route) checkedBinary(ctx context.Context, home string) (string, error) {
	r.mu.Lock()
	if r.binary != "" {
		binary := r.binary
		r.mu.Unlock()
		return binary, nil
	}
	r.mu.Unlock()

	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	r.mu.Lock()
	if r.binary != "" {
		binary := r.binary
		r.mu.Unlock()
		return binary, nil
	}
	r.mu.Unlock()

	upstream, err := r.upstream(ctx)
	if err != nil {
		return "", err
	}
	binary, err := exec.LookPath("agy")
	if err != nil {
		return "", fmt.Errorf("locate agy: %w", err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return "", fmt.Errorf("resolve agy executable: %w", err)
	}
	if err := upstream.SeedSharedIdentity(home); err != nil {
		return "", err
	}
	if err := upstream.CheckWorkerVersion(ctx, binary, filepath.Join(r.root, "neutral"), workerEnv(home, upstream)); err != nil {
		return "", err
	}
	r.mu.Lock()
	r.binary = binary
	r.mu.Unlock()
	return binary, nil
}
