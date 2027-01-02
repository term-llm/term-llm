package cmd

import (
	"time"

	appproxy "github.com/term-llm/term-llm/internal/app/proxy"
	"github.com/term-llm/term-llm/internal/cli"
)

func init() { serveCmd.AddCommand(newServeProxyCommand()) }
func proxyPreRun(cmd *cli.Command, args []string) error {
	return appproxy.ValidateProfiling(debugRaw, cpuProfile, memProfile, pprofFlag)
}
func newServeProxyCommand() *cli.Command {
	opts := appproxy.Options{}
	c := &cli.Command{Use: "proxy", Short: "Run a standalone configuration-driven credential proxy", Args: cli.NoArgs, Annotations: map[string]string{"isolated-startup": "true"}, PersistentPreRunE: proxyPreRun, RunE: func(c *cli.Command, _ []string) error { return appproxy.Run(c.Context(), opts, c.OutOrStdout()) }}
	c.Flags().StringVar(&opts.StateDir, "state-dir", "", "Private proxy state directory (default: user config directory/term-llm/proxy; separate from agent state)")
	c.Flags().StringVar(&opts.DebugPayloadDir, "debug-payload-dir", "", "Start raw payload capture in this private directory (also controllable in the Debug UI)")
	c.Flags().Int64Var(&opts.DebugPayloadMaxBytes, "debug-payload-max-bytes", 4<<20, "Maximum bytes per captured body or WebSocket direction")
	c.Flags().Int64Var(&opts.DebugPayloadMaxTotalBytes, "debug-payload-max-total-bytes", appproxy.DefaultDebugPayloadMaxTotalBytes, "Maximum retained capture-file bytes in the debug directory (also limited to 1,000 requests)")
	c.Flags().StringVar(&opts.Auth, "auth", "passkey", "Admin authentication: passkey or bearer (operator secret; token is an alias)")
	c.Flags().StringVar(&opts.PasskeyBootstrapTokenFile, "passkey-bootstrap-token-file", "", "Private one-use enrollment secret file (created automatically for local setup)")
	c.Flags().StringVar(&opts.PasskeyRecoveryTokenFile, "passkey-recovery-token-file", "", "Private one-use passkey recovery secret file (existing enrollment only)")
	c.Flags().StringVar(&opts.AdminTokenFile, "admin-token-file", "", "Private administrator secret file: sign-in token and Authorization: Bearer / X-Api-Key header (required with --auth bearer; optional with passkey)")
	c.Flags().StringVar(&opts.ConfigFile, "config", "", "Operator-owned route YAML; omit for editable UI-managed routes")
	c.Flags().StringVar(&opts.PublicURL, "public-url", "", "Browser HTTPS origin for remote access (default: http://localhost:<port> for loopback listeners)")
	c.Flags().StringVar(&opts.Host, "host", "127.0.0.1", "Listen host")
	c.Flags().IntVar(&opts.Port, "port", 8082, "Listen port")
	c.Flags().IntVar(&opts.MaxConcurrent, "max-concurrent", 64, "Maximum active forwarding requests (no queue)")
	c.Flags().Int64Var(&opts.MaxBody, "max-body-bytes", 64<<20, "Maximum streamed request body bytes")
	c.Flags().DurationVar(&opts.RequestTimeout, "request-timeout", 15*time.Minute, "How long a response may take to start, and then go without sending anything (MCP requests: total time)")
	c.Flags().IntVar(&opts.RetentionDays, "retention-days", 30, "Request metadata retention in days (batched deletion)")
	var host string
	var port int
	health := &cli.Command{Use: "health", Short: "Probe local proxy/store readiness without contacting upstreams", Args: cli.NoArgs, Annotations: map[string]string{"isolated-startup": "true"}, RunE: func(c *cli.Command, _ []string) error { return appproxy.Health(c.Context(), host, port) }}
	health.Flags().StringVar(&host, "host", "127.0.0.1", "Loopback readiness host")
	health.Flags().IntVar(&port, "port", 8082, "Readiness port")
	c.AddCommand(health)
	return c
}
