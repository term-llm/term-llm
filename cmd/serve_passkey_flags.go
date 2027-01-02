package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/passkeyauth"
)

func init() {
	f := serveCmd.Flags()
	f.StringVar(&serveFlags.PasskeyAuthFile, "passkey-auth-file", "", "Private Web passkey store (default: <data-dir>/web-auth/auth.json)")
	f.StringVar(&serveFlags.PasskeyBootstrapFile, "passkey-bootstrap-token-file", "", "Private file containing the first-passkey setup secret")
	f.StringVar(&serveFlags.PasskeyRecoveryFile, "passkey-recovery-token-file", "", "Private file containing a short-lived passkey recovery secret")
	f.BoolVar(&serveFlags.PrintPasskeyBootstrap, "print-passkey-bootstrap-token", false, "Explicitly allow printing the one-time setup code to non-interactive output")
	f.StringSliceVar(&serveFlags.PasskeyTrustedProxies, "passkey-trusted-proxy", nil, "Trusted proxy IP/CIDR for passkey and CSP report rate limits (repeatable; never determines the public origin)")
}

func bindPasskeySessionFlags(f *cli.FlagSet, idle, maxAge *time.Duration) {
	f.DurationVar(idle, "passkey-session-idle", 0, "Passkey session timeout without requests (default 12h; min 1m; cannot exceed --passkey-session-max-age)")
	f.DurationVar(maxAge, "passkey-session-max-age", 0, "Maximum passkey session age since login, regardless of activity (default 168h; max 9600h)")
}

// Explicit zero is invalid; only omitted flags should select the store defaults.
func validatePasskeySessionFlags(f *cli.FlagSet, mode string) error {
	idleSet, maxSet := f.Changed("passkey-session-idle"), f.Changed("passkey-session-max-age")
	if !idleSet && !maxSet {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(mode), "passkey") {
		return fmt.Errorf("--passkey-session-idle and --passkey-session-max-age require --auth passkey")
	}
	idle, _ := f.GetDuration("passkey-session-idle")
	maxAge, _ := f.GetDuration("passkey-session-max-age")
	if (idleSet && idle == 0) || (maxSet && maxAge == 0) {
		return fmt.Errorf("passkey session lifetimes must be at least one minute")
	}
	_, err := (passkeyauth.SessionLifetimes{Idle: idle, Absolute: maxAge}).Resolve()
	return err
}
