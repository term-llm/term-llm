package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Save writes the config to disk
func Save(cfg *Config) error {
	// Materialized roots and scoped credentials are runtime-only. Saving a
	// loaded delegated configuration would erase its original routing intent.
	if cfg.Proxy.materialized {
		return fmt.Errorf("cannot save a materialized proxy configuration; edit the source configuration instead")
	}
	for _, provider := range cfg.Providers {
		if provider.ProxyBinding != "" {
			return fmt.Errorf("cannot save a materialized proxy configuration; edit the source configuration instead")
		}
	}
	path, err := GetConfigPath()
	if err != nil {
		return err
	}

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	type saveProvider struct {
		Proxy                     *ProviderProxyConfig `yaml:"proxy,omitempty"`
		Type                      ProviderType         `yaml:"type,omitempty"`
		Model                     string               `yaml:"model,omitempty"`
		AllowedModels             []string             `yaml:"allowed_models,omitempty"`
		FastModel                 string               `yaml:"fast_model,omitempty"`
		FastProvider              string               `yaml:"fast_provider,omitempty"`
		ServiceTier               string               `yaml:"service_tier,omitempty"`
		Safe                      *bool                `yaml:"safe,omitempty"`
		UsePreviousResponseID     *bool                `yaml:"use_previous_response_id,omitempty"`
		RequestEncryptedReasoning *bool                `yaml:"request_encrypted_reasoning,omitempty"`
		Responses                 ResponsesConfig      `yaml:"responses,omitempty"`
		FileUpload                *FileUploadConfig    `yaml:"file_upload,omitempty"`
		BaseURL                   string               `yaml:"base_url,omitempty"`
		AppURL                    string               `yaml:"app_url,omitempty"`
		AppTitle                  string               `yaml:"app_title,omitempty"`
	}
	type saveExec struct {
		Suggestions int `yaml:"suggestions"`
	}
	type saveImage struct {
		Provider string `yaml:"provider,omitempty"`
	}
	type saveProxy struct {
		URL       string    `yaml:"url,omitempty"`
		Token     string    `yaml:"token,omitempty"`
		Tag       string    `yaml:"tag,omitempty"`
		Direct    []string  `yaml:"direct,omitempty"`
		Providers *[]string `yaml:"providers,omitempty"`
	}
	type saveConfig struct {
		Proxy           *saveProxy              `yaml:"proxy,omitempty"`
		MCP             *MCPConfig              `yaml:"mcp,omitempty"`
		DefaultProvider string                  `yaml:"default_provider,omitempty"`
		CredentialsDir  string                  `yaml:"credentials_dir,omitempty"`
		Exec            saveExec                `yaml:"exec"`
		Image           *saveImage              `yaml:"image,omitempty"`
		Providers       map[string]saveProvider `yaml:"providers,omitempty"`
	}

	saved := saveConfig{
		DefaultProvider: cfg.DefaultProvider,
		CredentialsDir:  cfg.CredentialsDir,
		Exec:            saveExec{Suggestions: cfg.Exec.Suggestions},
		Providers:       make(map[string]saveProvider, len(cfg.Providers)),
	}
	if p := cfg.Proxy; p.URL != "" || p.Token != "" || p.Tag != "" || len(p.Direct) != 0 || p.Providers != nil {
		saved.Proxy = &saveProxy{URL: p.URL, Token: p.Token, Tag: p.Tag, Direct: p.Direct}
		if p.Providers != nil {
			saved.Proxy.Providers = &p.Providers
		}
	}
	if saved.CredentialsDir == "" {
		// Setup creates a fresh Config: preserve the YAML path, never bake in
		// an effective environment override or erase an existing selection.
		saved.CredentialsDir, err = ReadCredentialsDir()
		if err != nil {
			return fmt.Errorf("preserve credentials_dir: %w", err)
		}
	}
	policy := cfg.MCP
	if len(policy.Servers) == 0 {
		// Setup wizards save a fresh config. Missing policy is not permission
		// to erase the existing guardrail, including when it cannot be read.
		policy, err = LoadMCPPolicy()
		if err != nil {
			return fmt.Errorf("preserve MCP policy: %w", err)
		}
	}
	if len(policy.Servers) != 0 {
		saved.MCP = &policy
	}
	if cfg.Image.Provider != "" {
		saved.Image = &saveImage{Provider: cfg.Image.Provider}
	}
	for name, p := range cfg.Providers {
		saved.Providers[name] = saveProvider{
			Proxy:                     p.Proxy,
			Type:                      p.Type,
			Model:                     p.Model,
			AllowedModels:             p.AllowedModels,
			FastModel:                 p.FastModel,
			FastProvider:              p.FastProvider,
			ServiceTier:               p.ServiceTier,
			Safe:                      p.Safe,
			UsePreviousResponseID:     p.UsePreviousResponseID,
			RequestEncryptedReasoning: p.RequestEncryptedReasoning,
			Responses:                 p.Responses,
			FileUpload:                p.FileUpload,
			BaseURL:                   p.BaseURL,
			AppURL:                    p.AppURL,
			AppTitle:                  p.AppTitle,
		}
	}

	allowedModels, err := providerAllowedModelsForSave(cfg)
	if err != nil {
		return fmt.Errorf("preserve provider model policy: %w", err)
	}
	for name, allowed := range allowedModels {
		p := saved.Providers[name]
		p.AllowedModels = allowed
		saved.Providers[name] = p
	}

	data, err := yaml.Marshal(saved)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	return WritePrivateConfigFile(path, data)
}
