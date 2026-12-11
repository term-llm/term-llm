package pricing

import "time"

// ReportedCopilot freezes trusted first-party metering from a completed 2xx
// response. On plans the credits count against the included allowance.
func ReportedCopilot(in MoneyInput, nanoAIU *int64, ended int64) *Money {
	if nanoAIU == nil || *nanoAIU < 0 || ended <= 0 || in.RefusedBeforeDispatch || (in.Billing != "plan" && in.Billing != "pay_as_you_go") {
		return nil
	}
	// One credit is 1e9 nano-AIU and buys US$0.01 (10,000 USD micros).
	// Round up once, without adding to the raw total (which could overflow).
	const nanoAIUPerUSDMicro = 100_000
	micros := *nanoAIU / nanoAIUPerUSDMicro
	if *nanoAIU%nanoAIUPerUSDMicro != 0 {
		micros++
	}
	const source = "GitHub Copilot reported AI credits (1 credit = US$0.01)"
	asOf := time.UnixMilli(ended).UTC().Format(time.DateOnly)
	if !validMoneyDate(asOf) {
		return nil
	}
	if in.Billing == "plan" {
		money := CalculateMoney(in, nil)
		money.APIEquivalent = &APIEquivalent{
			Kind: "estimated", Model: in.Model, Amount: &micros, Currency: "USD", Source: source, AsOf: asOf,
			Reason: "AI credits Copilot metered against the plan's included allowance; usage beyond the allowance may be billed separately.",
		}
		return &money
	}
	in.Charge = &MoneyCharge{AmountMicros: micros, Currency: "USD", Source: source, AsOf: asOf}
	money := CalculateMoney(in, nil)
	return &money
}
