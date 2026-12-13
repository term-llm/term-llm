package usage

import (
	"math"
	"testing"
	"time"
)

func TestAstra63Tariffs(t *testing.T) {
	const id = "gpt-6.3-astra"
	standard, ok := LookupOfflinePricing("openai", id)
	if !ok || standard.CacheWriteTTL != "30m" || standard.Base != (OfflineTokenPrices{8000000, 40000000, 400000, 10000000}) || standard.LongContext == nil || *standard.LongContext != (OfflineTokenPrices{16000000, 60000000, 800000, 20000000}) {
		t.Fatalf("standard: %+v", standard)
	}
	fast, ok := LookupOfflineOpenAISpeedPricing(id, "priority", time.Time{})
	if !ok || fast.Base != scaleOfflineTokens(standard.Base, 2) || fast.LongContext == nil || *fast.LongContext != scaleOfflineTokens(*standard.LongContext, 2) {
		t.Fatalf("fast: %+v", fast)
	}
	if _, ok := LookupOfflineOpenAISpeedPricing(id, "ultrafast", time.Now()); ok {
		t.Fatal("Ultrafast not supported")
	}
	if _, ok := LookupOfflinePricing("chatgpt", id); ok {
		t.Fatal("subscription is not metered API pricing")
	}
	for n, want := range map[int]float64{272000: (271998*8 + 0.4 + 10 + 40) / 1e6, 272001: (271999*16 + 0.8 + 20 + 60) / 1e6} {
		got := calculateCostWithPricing(UsageEntry{InputTokens: n - 2, CacheReadTokens: 1, CacheWriteTokens: 1, OutputTokens: 1}, bundledPricing[id])
		if math.Abs(got-want) > 1e-10 {
			t.Fatalf("%d tokens: %.8f, want %.8f", n, got, want)
		}
	}
}
