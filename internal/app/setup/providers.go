package setup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/oauth"
)

func inspectProvider(_ context.Context, cfg *config.Config, id string) providerStatus {
	p := providerStatus{ID: id}
	if cfg != nil {
		p.Enabled = cfg.ProviderConfiguredVia(id, nil) != ""
		if cfg.ProviderDisabled(id) {
			p.State, p.Reason = "unavailable", "Disabled in the existing configuration."
			return p
		}
		if proxyManaged(cfg, id) {
			p.Enabled = cfg.ProviderDeclared(id) || p.Enabled
			p.State, p.Reason = "unavailable", "Managed by the existing credential proxy."
			return p
		}
		pc := cfg.Providers[id]
		if config.InferProviderType(id, pc.Type) != config.InferProviderType(id, "") || config.ValidateProviderCompatibility(id, &pc) != nil {
			p.State, p.Reason = "unavailable", "The existing provider settings are not a local onboarding target."
			return p
		}
	}
	switch id {
	case "claude-bin", "agy-bin":
		p.State, p.Executable, p.Reason = inspectExecutable(id)
	case "chatgpt", "grok":
		p.State, p.Reason = inspectOAuth(cfg, id)
	}
	if cfg != nil && eligible(p) {
		p.Enabled = cfg.ProviderConfiguredVia(id, func(string) bool { return true }) != ""
	}
	return p
}

func proxyManaged(cfg *config.Config, id string) bool {
	pc := cfg.Providers[id]
	// Global proxy discovery is deliberately not performed. When it is
	// active, do not treat the local login as the configured route.
	global := cfg.Proxy.URL != "" && (cfg.Proxy.Providers == nil || len(cfg.Proxy.Providers) > 0)
	return pc.Proxy != nil || global
}

func eligible(p providerStatus) bool {
	return p.State == "credentials_found" || (p.ID == "claude-bin" || p.ID == "agy-bin") && p.State == "installed"
}

func inspectExecutable(id string) (state, executable, reason string) {
	name := "claude"
	if id == "agy-bin" {
		name = "agy"
	}
	executable = lookupExecutable(name)
	if executable == "" {
		return "missing", "", "Executable not found."
	}
	// These CLIs own their logins. Do not inspect personal tokens or the Keychain.
	return "installed", executable, "Sign-in was not verified."
}

func lookupExecutable(name string) string {
	if path, err := exec.LookPath(name); err == nil && filepath.IsAbs(path) {
		return path
	}
	home, err := os.UserHomeDir()
	if err == nil && filepath.IsAbs(home) {
		path, err := exec.LookPath(filepath.Join(home, ".local", "bin", name))
		if err == nil {
			return path
		}
	}
	return ""
}

func inspectOAuth(cfg *config.Config, id string) (state, reason string) {
	dir, err := credentialDir(cfg)
	if err != nil {
		return "unavailable", "Credential storage could not be located."
	}
	file, err := openRegular(filepath.Join(dir, id+"_oauth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "needs_sign_in", "No stored sign-in credentials."
	}
	const unreadable = "Stored credentials could not be read."
	if err != nil {
		return "unavailable", unreadable
	}
	defer file.Close()
	if id == "grok" {
		info, err := file.Stat()
		var cred credentials.GrokCredentials
		if err != nil || fileprivacy.CheckFile(info) != nil || !readCredential(file, 64<<10, &cred) ||
			strings.TrimSpace(cred.AccessToken) == "" || strings.TrimSpace(cred.RefreshToken) == "" ||
			cred.ExpiresAt <= 0 || !oauth.ValidGrokAccountID(cred.AccountID) {
			return "unavailable", unreadable
		}
		return oauthStatus(cred.IsExpired(), cred.RefreshToken)
	}
	var cred credentials.ChatGPTCredentials
	if !readCredential(file, 1<<20, &cred) || strings.TrimSpace(cred.AccessToken) == "" {
		return "unavailable", unreadable
	}
	return oauthStatus(cred.IsExpired(), cred.RefreshToken)
}

func readCredential(file *os.File, limit int64, target any) bool {
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	return err == nil && int64(len(data)) <= limit && json.Unmarshal(data, target) == nil
}

func credentialDir(cfg *config.Config) (string, error) {
	dir := os.Getenv("TERM_LLM_CREDENTIALS_DIR")
	if dir == "" && cfg != nil {
		dir = cfg.CredentialsDir
	}
	if dir == "" {
		return config.GetConfigDir()
	}
	home, _ := os.UserHomeDir()
	return config.ResolveCredentialsDir(dir, home)
}

func oauthStatus(expired bool, refreshToken string) (state, reason string) {
	if !expired {
		return "credentials_found", "Local sign-in credentials found."
	}
	if strings.TrimSpace(refreshToken) != "" {
		return "credentials_found", "Stored sign-in can attempt a refresh; refresh was not verified."
	}
	return "needs_sign_in", "Stored sign-in has expired."
}
