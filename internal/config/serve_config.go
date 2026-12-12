package config

// ServeConfig holds configuration for the serve command platforms.
type ServeConfig struct {
	Platforms              []string `mapstructure:"platforms" yaml:"platforms,omitempty"`
	ApprovalMode           string   `mapstructure:"approval_mode" yaml:"approval_mode,omitempty"`
	BasePath               string   `mapstructure:"base_path" yaml:"base_path,omitempty"`
	AutoTitle              bool     `mapstructure:"auto_title" yaml:"auto_title"`
	Title                  string   `mapstructure:"title" yaml:"title,omitempty"`
	DisableLocationSharing bool     `mapstructure:"disable_location_sharing" yaml:"disable_location_sharing,omitempty"`
	FilesDir               string   `mapstructure:"files_dir" yaml:"files_dir,omitempty"`
	WidgetsDir             string   `mapstructure:"widgets_dir" yaml:"widgets_dir,omitempty"`
	ExtensionsDir          string   `mapstructure:"extensions_dir" yaml:"extensions_dir,omitempty"`
	Extensions             []string `mapstructure:"extensions" yaml:"extensions,omitempty"`
	ResponseTimeout        string   `mapstructure:"response_timeout" yaml:"response_timeout,omitempty"` // Go duration string, e.g. "30m" or "1h"
	// CSP selects the web UI Content-Security-Policy mode: report-only, enforce or off.
	CSP      string              `mapstructure:"csp" yaml:"csp,omitempty"`
	Telegram TelegramServeConfig `mapstructure:"telegram" yaml:"telegram,omitempty"`
	WebPush  WebPushConfig       `mapstructure:"web_push" yaml:"web_push,omitempty"`
	MCP      ServeMCPConfig      `mapstructure:"mcp" yaml:"mcp,omitempty"`
	Projects ServeProjectsConfig `mapstructure:"projects" yaml:"projects,omitempty"`
}

// ServeProjectsConfig controls the optional Web UI project registry.
type ServeProjectsConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
}

// ServeMCPConfig configures the standalone term-llm serve mcp surface.
type ServeMCPConfig struct {
	ApprovalMode string `mapstructure:"approval_mode" yaml:"approval_mode,omitempty"`
}

// WebPushConfig holds VAPID keys for Web Push notifications.
type WebPushConfig struct {
	VAPIDPublicKey  string `mapstructure:"vapid_public_key" yaml:"vapid_public_key,omitempty"`
	VAPIDPrivateKey string `mapstructure:"vapid_private_key" yaml:"vapid_private_key,omitempty"`
	Subject         string `mapstructure:"subject" yaml:"subject,omitempty"` // mailto: or URL
}

// TelegramServeConfig holds configuration for the Telegram bot platform.
type TelegramServeConfig struct {
	Token            string   `mapstructure:"token" yaml:"token,omitempty"`
	AllowedUserIDs   []int64  `mapstructure:"allowed_user_ids" yaml:"allowed_user_ids,omitempty"`
	AllowedUsernames []string `mapstructure:"allowed_usernames" yaml:"allowed_usernames,omitempty"`
	IdleTimeout      int      `mapstructure:"idle_timeout" yaml:"idle_timeout,omitempty"`           // minutes
	InterruptTimeout int      `mapstructure:"interrupt_timeout" yaml:"interrupt_timeout,omitempty"` // seconds, 0 = default (3)
}
