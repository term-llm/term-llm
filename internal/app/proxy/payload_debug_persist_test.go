package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The admin Debug toggle must survive a proxy restart in both directions.
func TestPayloadDebugToggleSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin")
	if err := os.WriteFile(admin, []byte(strings.Repeat("a", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Auth: "token", StateDir: filepath.Join(dir, "state"), AdminTokenFile: admin}
	restart := func(s *Service) *Service {
		t.Helper()
		if s != nil {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		}
		next, err := Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { next.Close() })
		return next
	}
	enabled := func(s *Service) bool {
		t.Helper()
		status, err := s.payloadDebugStatus()
		if err != nil {
			t.Fatal(err)
		}
		return status.Enabled
	}

	s := restart(nil)
	if enabled(s) {
		t.Fatal("fresh proxy started with capture on")
	}
	if err := s.setPayloadDebugEnabled(true); err != nil {
		t.Fatal(err)
	}
	if s = restart(s); !enabled(s) {
		t.Fatal("enabled capture was forgotten across restart")
	}
	if err := s.setPayloadDebugEnabled(false); err != nil {
		t.Fatal(err)
	}
	if s = restart(s); enabled(s) {
		t.Fatal("disabled capture came back after restart")
	}
}
