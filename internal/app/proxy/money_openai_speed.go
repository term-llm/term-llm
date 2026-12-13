package proxy

import (
	"fmt"
	"net/http"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/usage"
)

type moneyRequestEvidence struct {
	started                time.Time
	requestedTier          string // ChatGPT API comparisons only; never actual API money.
	requestTierObserved    bool
	requestTierUnavailable bool
}

func requestPricingEvidence(rec *Record, route Route) moneyRequestEvidence {
	var e moneyRequestEvidence
	meta := rec.RequestMeta
	// A WS server creation time is not the request time; only a matched
	// client response.create can attest the date used for a promotion.
	if rec.Started > 0 && (rec.Status != http.StatusSwitchingProtocols || meta != nil && meta.Protocol == "responses") {
		e.started = time.UnixMilli(rec.Started)
	}
	if rec.Usage == nil || !usesRequestedChatGPTTier(route) {
		return e
	}
	e.requestedTier, e.requestTierObserved = observedResponsesRequestTier(rec)
	e.requestTierUnavailable = !e.requestTierObserved
	return e
}

func usesRequestedChatGPTTier(route Route) bool {
	return route.Billing == "plan" && isChatGPTAPIEquivalentEndpoint(route)
}

func observedResponsesRequestTier(rec *Record) (string, bool) {
	meta := rec.RequestMeta
	if meta == nil || meta.State != "observed" || meta.Protocol != "responses" || rec.Usage.Protocol != usagetap.Responses {
		return "", false
	}
	return meta.ServiceTier, true // Match an exact owner card before alias normalization.
}

func canonicalOpenAITier(tier string) string {
	if tier == "fast" {
		return "priority"
	}
	return tier
}

func isOpenAISpeedTier(tier string) bool {
	return canonicalOpenAITier(tier) == "priority" || tier == "ultrafast"
}

func finishOpenAISpeedMoney(in MoneyInput, observed *ObservedUsage, e moneyRequestEvidence, m Money) Money {
	if !singleReportedUsage(in, observed) || !openAISpeedUsageMatches(in, *observed, e.requestedTier != "") {
		m.Reason = "OpenAI Fast and Ultrafast prices require exact, complete single-response usage."
		return m
	}
	p, ok := usage.LookupOfflineOpenAISpeedPricing(in.Model, in.Tier, e.started)
	if !ok {
		m.Reason = fmt.Sprintf("No dated OpenAI rate for the exact response model %q and service tier %q at the request time.", in.Model, in.Tier)
		return m
	}
	return pricing.OpenAITariff(in, p, observed.Usage.CacheWrite, m)
}

func openAISpeedUsageMatches(in MoneyInput, obs ObservedUsage, requested bool) bool {
	return (requested || canonicalOpenAITier(obs.Usage.Tier) == in.Tier) && openAITokenSplitMatches(in, obs)
}

// Responses includes both reads and writes in input_tokens. Verify the split
// made by InputFromUsage rather than rejecting every nonzero write counter.
func openAITokenSplitMatches(in MoneyInput, obs ObservedUsage) bool {
	u := obs.Usage
	return (obs.Protocol == usagetap.Responses || obs.Protocol == usagetap.ChatCompletions) &&
		u.Model == in.Model && u.Input >= 0 && u.Output >= 0 &&
		u.CachedInput >= 0 && u.CachedInput <= u.Input && u.CacheWrite >= -1 && u.CacheWrite <= u.Input-u.CachedInput &&
		in.InputTokens == u.Input-u.CachedInput-max(u.CacheWrite, 0) && in.CacheReadTokens == u.CachedInput &&
		in.OutputTokens == u.Output && in.CacheWriteTokens == max(u.CacheWrite, 0)
}
