package serve

import (
	"context"
	"log"
	goruntime "runtime"
	"time"

	bootstrap "github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/app/serve/hubnode"
	"github.com/term-llm/term-llm/internal/config"
)

// localNetworkConfigWait bounds how long serve keeps retrying configuration
// load while macOS Local Network privacy blocks a private-address dependency
// such as a LAN proxy. macOS authorizes a new build only while the process
// keeps running, so exiting at once leaves a launchd service in a restart loop
// that never gets the permission (or gives the user time to grant it).
const (
	localNetworkConfigWait     = 10 * time.Minute
	localNetworkConfigMaxDelay = 10 * time.Second
)

func loadServeConfig(ctx context.Context) (*config.Config, error) {
	return loadConfigAwaitingLocalNetwork(ctx, bootstrap.LoadConfigWithSetup, log.Printf, goruntime.GOOS, localNetworkConfigWait, sleepContext)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func loadConfigAwaitingLocalNetwork(ctx context.Context, load func() (*config.Config, error), logf func(string, ...any), goos string, maxWait time.Duration, sleep func(context.Context, time.Duration) bool) (*config.Config, error) {
	var waited time.Duration
	delay := time.Second
	logged := false
	for {
		cfg, err := load()
		if err == nil {
			if logged {
				logf("serve: local network access granted; configuration loaded")
			}
			return cfg, nil
		}
		ip := hubnode.LocalNetworkBlockedIP(goos, err)
		if ip == nil || waited+delay > maxWait {
			return nil, err
		}
		if !logged {
			logged = true
			logf("serve: %v", err)
			logf("serve: %s is a local-network address and macOS Local Network privacy is blocking this process. "+
				"Waiting up to %s for authorization (new builds are usually authorized within seconds while the process keeps running; "+
				"otherwise enable Term LLM in System Settings > Privacy & Security > Local Network).", ip, maxWait)
		}
		if !sleep(ctx, delay) {
			return nil, err
		}
		waited += delay
		delay = min(delay*2, localNetworkConfigMaxDelay)
	}
}
