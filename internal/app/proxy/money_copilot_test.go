package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFinalizeCopilotMoney(t *testing.T) {
	s := testService(t)
	const copilot = "https://api.business.githubcopilot.com"
	const stream = "data: " + `{"model":"gemini-4-neon","usage":{"prompt_tokens":308,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":47,"total_tokens":355,"reasoning_tokens":45},"copilot_usage":{"total_nano_aiu":162900000}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name, billing, origin, route, outcome string
		status                                int
		kind                                  string
		wantAmount                            bool
	}{
		{"plan", "plan", copilot, "work", "complete", 200, "included", true},
		{"pay as you go", "pay_as_you_go", copilot, "work", "complete", 200, "charged", true},
		{"unspecified", "unspecified", copilot, "work", "complete", 200, "unspecified", false},
		{"incomplete", "pay_as_you_go", copilot, "work", "incomplete", 200, "unpriced", false},
		{"unsuccessful", "pay_as_you_go", copilot, "work", "http_error", 502, "unpriced", false},
		{"route name is not evidence", "pay_as_you_go", "https://compatible.example", "copilot", "complete", 200, "unpriced", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := Route{Name: tc.route, Upstream: tc.origin, Billing: tc.billing, Usage: "auto"}
			rec := Record{Outcome: tc.outcome, Status: tc.status, Ended: time.Date(2026, 12, 7, 1, 0, 0, 0, time.FixedZone("UTC+2", 7200)).UnixMilli()}
			req, err := http.NewRequest(http.MethodPost, tc.origin+"/chat/completions", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp := &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
			ObserveResponseUsage(route, resp, &rec)
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			s.finalizeMoney(&rec, route)
			money := rec.Money
			if money == nil || money.Billing != tc.billing || money.Kind != tc.kind {
				t.Fatalf("unexpected billing state: %+v", money)
			}
			amount, currency, source, asOf := money.Amount, money.Currency, money.Source, money.AsOf
			if tc.billing == "plan" {
				e := money.APIEquivalent
				if money.Amount != nil || e == nil || e.Kind != "estimated" || e.Model != "gemini-4-neon" || !strings.Contains(e.Reason, "included allowance") {
					t.Fatalf("expected a separate plan equivalent, got money=%+v equivalent=%+v", money, e)
				}
				amount, currency, source, asOf = e.Amount, e.Currency, e.Source, e.AsOf
			}
			if !tc.wantAmount {
				if amount != nil {
					t.Fatalf("unexpected provider-reported price: %+v", money)
				}
			} else if amount == nil || *amount != 1629 || currency != "USD" || !strings.Contains(source, "GitHub Copilot reported AI credits") || asOf != "2026-12-06" {
				t.Fatalf("incorrect Copilot price: %+v equivalent=%+v", money, money.APIEquivalent)
			}
		})
	}
}
