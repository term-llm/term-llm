package usage

import "time"

const openAISpeedContextThreshold = 272_000

// Midnight March 1, 2027 in Pacific time is 08:00 UTC (PST).
var openAIUltrafastListStart = time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)

// Exact model IDs, verified 2026-12-01. For models with both contexts the
// published Fast rates are twice these Standard rates. The write column is
// the published 30m tariff; the 12h tariff is double and never assumed.
var openAISpeedBase = map[string][2]OfflineTokenPrices{
	"gpt-6.3-astra": {{8_000_000, 40_000_000, 400_000, 10_000_000}, {16_000_000, 60_000_000, 800_000, 20_000_000}},
	"gpt-6.2-astra": {{8_000_000, 40_000_000, 400_000, 10_000_000}, {16_000_000, 60_000_000, 800_000, 20_000_000}},
	"gpt-6.2-sol":   {{2_000_000, 10_000_000, 100_000, 2_500_000}, {4_000_000, 15_000_000, 200_000, 5_000_000}},
	"gpt-6-astra":   {{10_000_000, 50_000_000, 1_000_000, 12_500_000}, {20_000_000, 75_000_000, 2_000_000, 25_000_000}},
	"gpt-6.1-sol":   {{2_000_000, 10_000_000, 100_000, 2_500_000}, {4_000_000, 15_000_000, 200_000, 5_000_000}},
	"gpt-6.1-terra": {{1_000_000, 5_000_000, 50_000, 1_250_000}, {2_000_000, 7_500_000, 100_000, 2_500_000}},
	"gpt-6-luna":    {{100_000, 500_000, 10_000, 125_000}, {200_000, 750_000, 20_000, 250_000}},
	"gpt-6-sol":     {{2_000_000, 10_000_000, 200_000, 2_500_000}, {4_000_000, 15_000_000, 400_000, 5_000_000}},
	"gpt-5.6-sol":   {{4_000_000, 20_000_000, 400_000, 5_000_000}, {8_000_000, 30_000_000, 800_000, 10_000_000}},
	"gpt-5.6-terra": {{2_000_000, 12_000_000, 200_000, 2_500_000}, {4_000_000, 18_000_000, 400_000, 5_000_000}},
	"gpt-5.6-luna":  {{200_000, 1_200_000, 20_000, 250_000}, {400_000, 1_800_000, 40_000, 500_000}},
}

// Older models have individually published Fast rates, not a shared multiplier.
var openAIFastLegacy = map[string]OfflineTokenPrices{
	"gpt-5.5":       {12_500_000, 75_000_000, 1_250_000, 0},
	"gpt-5.4":       {5_000_000, 30_000_000, 500_000, 0},
	"gpt-5.4-mini":  {1_500_000, 9_000_000, 150_000, 0},
	"gpt-5.3-codex": {3_500_000, 28_000_000, 350_000, 0},
	"gpt-5.2":       {3_500_000, 28_000_000, 350_000, 0},
	"gpt-5.1":       {2_500_000, 20_000_000, 250_000, 0},
	"gpt-5":         {2_500_000, 20_000_000, 250_000, 0},
	"gpt-5-mini":    {450_000, 3_600_000, 45_000, 0},
	"gpt-4.1":       {3_500_000, 14_000_000, 875_000, 0},
	"gpt-4.1-mini":  {700_000, 2_800_000, 175_000, 0},
	"gpt-4o":        {4_250_000, 17_000_000, 2_125_000, 0},
	"gpt-4o-mini":   {250_000, 1_000_000, 125_000, 0},
	"o3":            {3_500_000, 14_000_000, 875_000, 0},
}

// LookupOfflineOpenAISpeedPricing uses only dated, exact public OpenAI rates.
// The caller must establish the upstream, model, and tier. A positive context
// threshold with no LongContext rates means only short context is published.
func LookupOfflineOpenAISpeedPricing(model, tier string, started time.Time) (OfflinePricing, bool) {
	const source = "Bundled OpenAI pricing (https://developers.openai.com/api/docs/pricing)"
	p := OfflinePricing{Currency: "USD", AsOf: "2026-12-01"}
	multiplier := int64(2)
	switch tier {
	case "priority", "fast":
		p.Source = source + " — Fast"
		if model == "gpt-6.3-astra" {
			p.AsOf = "2026-12-11"
		}
		if price, ok := openAIFastLegacy[model]; ok {
			p.Base = price
			if model == "gpt-5.5" || model == "gpt-5.4" {
				p.LongContextThreshold = openAISpeedContextThreshold
			}
			return p, true
		}
	case "ultrafast":
		p.Source = source + " — Ultrafast"
		multiplier = 6
		switch model {
		case "gpt-6-astra", "gpt-6.1-sol":
		case "gpt-6.2-astra", "gpt-6.2-sol":
			if started.IsZero() {
				return OfflinePricing{}, false
			}
			if started.Before(openAIUltrafastListStart) {
				multiplier = 3
				p.Source += " (promotion)"
			} else {
				p.Source += " (list)"
			}
		default:
			return OfflinePricing{}, false
		}
	default:
		return OfflinePricing{}, false
	}
	rates, ok := openAISpeedBase[model]
	if !ok {
		return OfflinePricing{}, false
	}
	p.Base = scaleOfflineTokens(rates[0], multiplier)
	long := scaleOfflineTokens(rates[1], multiplier)
	p.LongContext, p.LongContextThreshold = &long, openAISpeedContextThreshold
	p.CacheWriteTTL = "30m"
	return p, true
}

func scaleOfflineTokens(r OfflineTokenPrices, multiplier int64) OfflineTokenPrices {
	return OfflineTokenPrices{Input: r.Input * multiplier, Output: r.Output * multiplier, CacheRead: r.CacheRead * multiplier, CacheWrite: r.CacheWrite * multiplier}
}
