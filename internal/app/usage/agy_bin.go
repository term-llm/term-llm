package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/factory"
	"github.com/term-llm/term-llm/internal/llm/providerusage"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

type agyBinUsageEnvelope struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	NumTurns       int    `json:"num_turns"`
	Usage          struct {
		InputTokens     int `json:"input_tokens"`
		OutputTokens    int `json:"output_tokens"`
		ThinkingTokens  int `json:"thinking_tokens"`
		CacheReadTokens int `json:"cache_read_tokens"`
		TotalTokens     int `json:"total_tokens"`
	} `json:"usage"`
	Command *struct {
		Name string          `json:"name"`
		Data json.RawMessage `json:"data"`
	} `json:"command"`
}

type agyBinUsageReport struct {
	Description string             `json:"description,omitempty"`
	Groups      []agyBinUsageGroup `json:"groups"`
}

type agyBinUsageGroup struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Buckets     []agyBinUsageBucket `json:"buckets"`
}

type agyBinUsageBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time,omitempty"`
	Disabled          bool     `json:"disabled,omitempty"`
}

func validateAgyBinUsageFlags(cmd interface{ Flags() *pflag.FlagSet }) error {
	var incompatible []string
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if flag.Name != "provider" && flag.Name != "json" {
			incompatible = append(incompatible, "--"+flag.Name)
		}
	})
	if len(incompatible) > 0 {
		sort.Strings(incompatible)
		return fmt.Errorf("%s cannot be used with --provider agy-bin; live subscription usage only supports --json", strings.Join(incompatible, ", "))
	}
	return nil
}

func runAgyBinUsage(parent context.Context, out io.Writer, jsonOutput bool) error {
	return runAgyBinUsageFor(parent, nil, proxyclient.AgyNativeKind, out, jsonOutput)
}

func runAgyBinUsageFor(parent context.Context, cfg *config.Config, providerName string, out io.Writer, jsonOutput bool) error {
	handle := func(raw json.RawMessage, report agyBinUsageReport, source string) error {
		if jsonOutput {
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, raw, "", "  "); err != nil {
				return fmt.Errorf("format agy usage response: %w", err)
			}
			_, err := fmt.Fprintln(out, pretty.String())
			return err
		}
		return writeAgyBinUsageWithSource(out, report, time.Now(), providerUsageFormatOptions(out), source)
	}
	if cfg != nil {
		return withAgyBinUsageWithConfig(parent, cfg, providerName, handle)
	}
	return withAgyBinUsageFor(parent, providerName, handle)
}

// withAgyBinUsage fetches agy's quota data and passes it to handle. One
// redaction scope keeps the proxy token out of every error, including handle's.
func withAgyBinUsage(parent context.Context, handle func(raw json.RawMessage, report agyBinUsageReport, source string) error) error {
	return withAgyBinUsageFor(parent, proxyclient.AgyNativeKind, handle)
}

func withAgyBinUsageFor(parent context.Context, providerName string, handle func(raw json.RawMessage, report agyBinUsageReport, source string) error) error {
	cfg, err := loadProviderUsageConfig()
	if err != nil {
		return fmt.Errorf("could not load Antigravity proxy usage configuration: %w", err)
	}
	return withAgyBinUsageWithConfig(parent, cfg, providerName, handle)
}

func withAgyBinUsageWithConfig(ctx context.Context, cfg *config.Config, providerName string, handle func(json.RawMessage, agyBinUsageReport, string) error) (retErr error) {
	var pc *config.ProviderConfig
	if cfg != nil {
		pc = cfg.GetProviderConfig(providerName)
	}
	if err := config.ValidateProviderCompatibility(providerName, pc); err != nil {
		return err
	}
	root, err := pc.AgyProxyRoot()
	if err != nil {
		return err
	}
	source := "Live from agy (safe)"
	timeout := 20 * time.Second
	if root != "" {
		binding, err := proxyclient.ResolveAgyNativeBinding(root)
		if err != nil {
			return err
		}
		defer func() { retErr = redactAgyProxyToken(retErr, binding.Token) }()
		source = "Live through credential proxy"
		// Bound mode covers proxy discovery, one-time sandboxed --version, seeding, and usage.
		timeout = 45 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := readAgyUsage(ctx, pc)
	if err != nil {
		return err
	}
	raw, report, err := parseAgyBinUsageOutput(output)
	if err != nil {
		return err
	}
	return handle(raw, report, source)
}

var readAgyUsage = func(ctx context.Context, pc *config.ProviderConfig) ([]byte, error) {
	p, err := factory.NewAgyProvider(pc)
	if err != nil {
		return nil, err
	}
	return p.ReadUsage(ctx)
}

func parseAgyBinUsageOutput(output []byte) (json.RawMessage, agyBinUsageReport, error) {
	var envelope agyBinUsageEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(output), &envelope); err != nil {
		return nil, agyBinUsageReport{}, fmt.Errorf("decode agy usage response: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(envelope.Status), "success") {
		detail := strings.TrimSpace(envelope.Response)
		if detail == "" {
			detail = "unknown error"
		}
		return nil, agyBinUsageReport{}, fmt.Errorf("agy usage request failed: %s", detail)
	}
	if strings.TrimSpace(envelope.ConversationID) != "" || envelope.NumTurns != 0 || envelope.Usage.InputTokens != 0 ||
		envelope.Usage.OutputTokens != 0 || envelope.Usage.ThinkingTokens != 0 || envelope.Usage.CacheReadTokens != 0 ||
		envelope.Usage.TotalTokens != 0 {
		return nil, agyBinUsageReport{}, errors.New("agy started or persisted an agent turn for usage; refusing the result (update agy before retrying)")
	}
	if envelope.Command == nil || !strings.EqualFold(strings.TrimSpace(envelope.Command.Name), "usage") || len(envelope.Command.Data) == 0 {
		return nil, agyBinUsageReport{}, errors.New("agy did not return structured usage data; update agy")
	}
	var report agyBinUsageReport
	if err := json.Unmarshal(envelope.Command.Data, &report); err != nil {
		return nil, agyBinUsageReport{}, fmt.Errorf("decode structured agy usage data: %w", err)
	}
	if len(report.Groups) == 0 {
		return nil, agyBinUsageReport{}, errors.New("agy usage response did not contain quota groups")
	}
	raw := append(json.RawMessage(nil), envelope.Command.Data...)
	return raw, report, nil
}

func writeAgyBinUsageWithOptions(out io.Writer, report agyBinUsageReport, now time.Time, opts providerusage.FormatOptions) error {
	return writeAgyBinUsageWithSource(out, report, now, opts, "Live from agy")
}

func writeAgyBinUsageWithSource(out io.Writer, report agyBinUsageReport, now time.Time, opts providerusage.FormatOptions, source string) error {
	providerReport, err := normalizeAgyBinUsage(report)
	if err != nil {
		return err
	}
	providerReport.Source = source
	_, err = fmt.Fprintln(out, providerusage.FormatWithOptions(providerReport, now, opts))
	return err
}

func normalizeAgyBinUsage(report agyBinUsageReport) (*providerusage.Report, error) {
	providerReport := &providerusage.Report{Provider: "antigravity", Source: "Live from agy"}
	for groupIndex, group := range report.Groups {
		limit := providerusage.Limit{
			ID:      agyUsageID(group.Name, groupIndex),
			Name:    strings.TrimSpace(group.Name),
			Allowed: true,
		}
		var extras []providerusage.Limit
		for bucketIndex, bucket := range group.Buckets {
			window, err := agyUsageWindow(bucket)
			if err != nil {
				return nil, err
			}
			if window == nil {
				continue
			}
			reached := bucket.Disabled || window.UsedPercent >= 100
			if reached {
				limit.Allowed = false
				limit.LimitReached = true
			}
			switch strings.ToLower(strings.TrimSpace(bucket.Window)) {
			case "5h", "five_hour", "five-hour":
				if limit.PrimaryWindow == nil {
					limit.PrimaryWindow = window
					continue
				}
			case "weekly", "week", "7d":
				if limit.SecondaryWindow == nil {
					limit.SecondaryWindow = window
					continue
				}
			default:
				if limit.PrimaryWindow == nil {
					limit.PrimaryWindow = window
					continue
				}
				if limit.SecondaryWindow == nil {
					limit.SecondaryWindow = window
					continue
				}
			}
			extras = append(extras, providerusage.Limit{
				ID:            agyUsageID(bucket.ID, bucketIndex),
				Name:          strings.TrimSpace(bucket.Name),
				Allowed:       !reached,
				LimitReached:  reached,
				PrimaryWindow: window,
			})
		}
		if limit.Name == "" {
			limit.Name = limit.ID
		}
		if limit.PrimaryWindow != nil || limit.SecondaryWindow != nil {
			providerReport.Limits = append(providerReport.Limits, limit)
		}
		providerReport.Limits = append(providerReport.Limits, extras...)
	}
	if len(providerReport.Limits) == 0 {
		return nil, errors.New("agy usage response did not contain usable quota buckets")
	}
	return providerReport, nil
}

func agyUsageWindow(bucket agyBinUsageBucket) (*providerusage.Window, error) {
	if bucket.RemainingFraction == nil {
		return nil, nil
	}
	remaining := min(1, max(0, *bucket.RemainingFraction))
	window := &providerusage.Window{
		Label:           agyUsageWindowLabel(bucket),
		UsedPercent:     (1 - remaining) * 100,
		DurationMinutes: agyUsageWindowDuration(bucket.Window),
	}
	if reset := strings.TrimSpace(bucket.ResetTime); reset != "" {
		parsed, err := time.Parse(time.RFC3339, reset)
		if err != nil {
			return nil, fmt.Errorf("decode agy quota bucket %q reset time %q: %w", bucket.ID, reset, err)
		}
		window.ResetsAt = parsed
	}
	return window, nil
}

func agyUsageWindowLabel(bucket agyBinUsageBucket) string {
	switch strings.ToLower(strings.TrimSpace(bucket.Window)) {
	case "5h", "five_hour", "five-hour":
		return "5 hour window"
	case "weekly", "week", "7d":
		return "1 week window"
	}
	label := strings.TrimSpace(strings.TrimSuffix(bucket.Name, " Remaining"))
	if label != "" {
		return label
	}
	return "Usage window"
}

func agyUsageWindowDuration(window string) int {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h", "five_hour", "five-hour":
		return 5 * 60
	case "weekly", "week", "7d":
		return 7 * 24 * 60
	default:
		return 0
	}
}

func agyUsageID(value string, fallback int) string {
	id := strings.ToLower(strings.TrimSpace(value))
	id = strings.NewReplacer(" ", "_", "-", "_", "/", "_").Replace(id)
	id = strings.Trim(id, "_")
	if id == "" {
		return fmt.Sprintf("quota_%d", fallback+1)
	}
	return id
}
