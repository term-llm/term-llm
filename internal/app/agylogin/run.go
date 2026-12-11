package agylogin

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
)

// Run attaches agy's own interactive authentication flow to the caller's terminal.
// term-llm never handles the resulting token or keychain entry.
func Run(ctx context.Context, profile string, in io.Reader, out, stderr io.Writer, purge bool) error {
	cfg, err := config.LoadWithoutCredentials()
	if err != nil {
		return fmt.Errorf("load agy login profile: %w", err)
	}
	if err := checkLoginProfile(cfg, profile); err != nil {
		return err
	}
	command, err := agyacp.LoginCommand(ctx)
	if err != nil {
		return err
	}
	if purge {
		if err := PurgeLegacyCopies(); err != nil {
			return err
		}
	}
	command.Stdin = in
	command.Stdout = out
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("agy login: %w", err)
	}
	return nil
}

// With no argument prefer the active agy profile, then the canonical provider.
// If the canonical provider is absent or disabled, scan enabled aliases: a
// personal alias can use the shared personal store, while a proxy-only
// configuration must not start a personal login instead.
func checkLoginProfile(cfg *config.Config, name string) error {
	if name == "" {
		name = defaultLoginProfile(cfg)
	}
	pc := cfg.GetProviderConfig(name)
	var typ config.ProviderType
	if pc != nil {
		typ = pc.Type
	}
	if config.InferProviderType(name, typ) != config.ProviderTypeAgyBin {
		return fmt.Errorf("%q is not an agy-bin profile", name)
	}
	root, err := pc.AgyProxyRoot()
	if err != nil {
		return err
	}
	if root != "" {
		return fmt.Errorf("agy-bin profile %q gets its identity from the credential proxy; ask the proxy operator to enroll with `term-llm proxy run agy -- acp --login`", name)
	}
	return nil
}

func defaultLoginProfile(cfg *config.Config) string {
	if cfg == nil {
		return "agy-bin"
	}
	if pc := cfg.GetActiveProviderConfig(); pc != nil && !cfg.ProviderDisabled(cfg.DefaultProvider) && config.InferProviderType(cfg.DefaultProvider, pc.Type) == config.ProviderTypeAgyBin {
		return cfg.DefaultProvider
	}
	if cfg.ProviderDeclared("agy-bin") && !cfg.ProviderDisabled("agy-bin") {
		return "agy-bin"
	}
	aliases := make([]string, 0, len(cfg.Providers))
	for alias := range cfg.Providers {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	firstBound := ""
	for _, alias := range aliases {
		pc := cfg.Providers[alias]
		if cfg.ProviderDisabled(alias) || !cfg.ProviderDeclared(alias) || config.InferProviderType(alias, pc.Type) != config.ProviderTypeAgyBin {
			continue
		}
		if root, err := pc.AgyProxyRoot(); err == nil && root == "" {
			return alias
		}
		if firstBound == "" {
			firstBound = alias
		}
	}
	if firstBound != "" {
		return firstBound
	}
	return "agy-bin"
}
