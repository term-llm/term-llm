package usage

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

//go:embed testdata/agy-usage-1.5.25.json
var safeUsageFixture []byte

func stubAgyUsage(t *testing.T, read func(context.Context, *config.ProviderConfig) ([]byte, error)) {
	t.Helper()
	old := readAgyUsage
	t.Cleanup(func() { readAgyUsage = old })
	readAgyUsage = read
}

func stubOfficialUsage(t *testing.T) {
	t.Helper()
	stubAgyUsage(t, func(context.Context, *config.ProviderConfig) ([]byte, error) { return safeUsageFixture, nil })
}

func TestOfficialUsageDispatchParsesEnvelope(t *testing.T) {
	stubOfficialUsage(t)
	report, err := LiveReportWithConfig(context.Background(), nil, "agy-bin")
	if err != nil || report == nil || len(report.Limits) != 2 || report.Source != "Live from agy (safe)" {
		t.Fatalf("report: %+v (%v)", report, err)
	}
}

func TestAgyUsageLoadErrorPreservesCause(t *testing.T) {
	old := loadProviderUsageConfig
	t.Cleanup(func() { loadProviderUsageConfig = old })
	underlying := errors.New("configuration unavailable")
	loadProviderUsageConfig = func() (*config.Config, error) { return nil, underlying }
	err := withAgyBinUsage(context.Background(), nil)
	if !errors.Is(err, underlying) || !strings.Contains(err.Error(), "could not load Antigravity proxy usage configuration") {
		t.Fatal(err)
	}
}
