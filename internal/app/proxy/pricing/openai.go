package pricing

import "github.com/term-llm/term-llm/internal/usage"

// OpenAITariff applies the whole-request cutoff to a dated first-party rate.
func OpenAITariff(in MoneyInput, p usage.OfflinePricing, writes int64, m Money) Money {
	total, ok := TotalInput(in)
	if !ok {
		return m
	}
	selected := p.Base
	if p.LongContextThreshold > 0 && total > p.LongContextThreshold {
		if p.LongContext == nil {
			m.Reason = "No published long-context rate for this OpenAI model and service tier."
			return m
		}
		selected = *p.LongContext
		p.Source += " (whole-request long-context rates)"
	}

	card := MoneyRate{Provider: in.Provider, Model: in.Model, Tier: in.Tier, Currency: p.Currency, Source: p.Source, AsOf: p.AsOf,
		Input: &selected.Input, Output: &selected.Output, CacheRead: &selected.CacheRead}
	if writes > 0 && selected.CacheWrite == 0 {
		return Money{Billing: in.Billing, Kind: "unpriced", Reason: "No published cache-write rate for this OpenAI model and service tier."}
	}
	if writes != 0 && selected.CacheWrite > 0 {
		card.CacheWrite = &selected.CacheWrite
	}
	return OpenAICard(in, card, writes, p.CacheWriteTTL)
}

// OpenAICard retains the supplied rate and marks uncertain writes as a
// lower bound, whether the rate comes from the catalog or a bundled tariff.
func OpenAICard(in MoneyInput, card MoneyRate, writes int64, ttl string) Money {
	// Both published write tariffs exceed normal input. Without a count, the
	// input rate is a lower bound, not an assertion of zero writes. With a
	// count but no TTL, only the lowest published write rate (30m) is defensible.
	var floorReason string
	switch {
	case writes > 0:
		floorReason = "Cache-write TTL is not reported; lower bound uses the lowest published write rate (" + ttl + ")."
	case writes < 0 && card.CacheWrite != nil && *card.CacheWrite > 0:
		card.CacheWrite = nil
		floorReason = "Separate cache-write usage is not reported; lower bound excludes any cache-write premium."
	}
	if floorReason == "" {
		return CalculateMoney(in, []MoneyRate{card})
	}
	in.UsageState = "partial" // Mark the resulting dollar estimate as a lower bound, not the observed token counters.
	money := CalculateMoney(in, []MoneyRate{card})
	if money.Kind == "estimated_floor" {
		money.Reason = floorReason
	}
	return money
}
