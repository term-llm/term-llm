package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
)

func blockedLocalNetworkErr(ip string) error {
	opErr := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 443}, Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}
	return fmt.Errorf("failed to load config: proxy provider discovery failed: %w", &url.Error{Op: "Get", URL: "https://proxy.example/", Err: opErr})
}

func TestLoadConfigAwaitingLocalNetwork(t *testing.T) {
	blocked := blockedLocalNetworkErr("10.0.0.54")
	other := errors.New("bad config")
	public := blockedLocalNetworkErr("8.8.8.8")
	tests := []struct {
		name       string
		goos       string
		errs       []error
		maxWait    time.Duration
		cancel     bool
		wantErr    error
		wantLoads  int
		wantSleeps []time.Duration
		wantLog    bool
	}{
		{name: "blocked then granted", goos: "darwin", errs: []error{blocked, blocked, blocked, nil}, maxWait: time.Minute, wantLoads: 4, wantSleeps: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, wantLog: true},
		{name: "backoff caps and gives up", goos: "darwin", errs: []error{blocked, blocked, blocked, blocked, blocked, blocked, blocked}, maxWait: 30 * time.Second, wantErr: blocked, wantLoads: 6, wantSleeps: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second}, wantLog: true},
		{name: "cancelled while waiting", goos: "darwin", errs: []error{blocked}, maxWait: time.Minute, cancel: true, wantErr: blocked, wantLoads: 1, wantSleeps: []time.Duration{time.Second}, wantLog: true},
		{name: "other errors fail fast", goos: "darwin", errs: []error{other}, maxWait: time.Minute, wantErr: other, wantLoads: 1},
		{name: "linux fails fast", goos: "linux", errs: []error{blocked}, maxWait: time.Minute, wantErr: blocked, wantLoads: 1},
		{name: "public address fails fast", goos: "darwin", errs: []error{public}, maxWait: time.Minute, wantErr: public, wantLoads: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loads := 0
			load := func() (*config.Config, error) {
				err := tc.errs[min(loads, len(tc.errs)-1)]
				loads++
				if err != nil {
					return nil, err
				}
				return &config.Config{}, nil
			}
			var logs []string
			logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			var sleeps []time.Duration
			recordSleep := func(_ context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return !tc.cancel
			}
			cfg, err := loadConfigAwaitingLocalNetwork(context.Background(), load, logf, tc.goos, tc.maxWait, recordSleep)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil || cfg == nil {
				t.Fatalf("load failed: %v", err)
			}
			if loads != tc.wantLoads {
				t.Fatalf("loads = %d, want %d", loads, tc.wantLoads)
			}
			if fmt.Sprint(sleeps) != fmt.Sprint(tc.wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
			}
			joined := strings.Join(logs, "\n")
			if tc.wantLog != strings.Contains(joined, "Privacy & Security > Local Network") {
				t.Fatalf("unexpected logs: %q", joined)
			}
			if tc.wantLog && strings.Count(joined, "Privacy & Security") != 1 {
				t.Fatalf("hint should be logged once: %q", joined)
			}
		})
	}
}
