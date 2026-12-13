package proxy

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const astraCatalog = `{"openai":{"models":{"gpt-6.3-astra":{"cost":{"input":8,"output":40,"cache_read":0.4,"cache_write":10,"tiers":[{"input":16,"output":60,"cache_read":0.8,"cache_write":20,"tier":{"type":"context","size":272000}}]}}}}}`

func TestAstraProxyPrice(t *testing.T) {
	s := testService(t)
	route := Route{Name: "home", Upstream: "https://chatgpt.com/backend-api/codex", Account: "fixture", Billing: "plan", Usage: "auto"}
	const model = "gpt-6.3-astra"
	for _, cat := range []struct{ name, body string }{{"before catalog update", openAISpeedCatalogFixture}, {"current catalog", astraCatalog}} {
		s.pricing = proxyCatalog(t, cat.body)
		for _, tc := range []struct {
			name, settings, writes     string
			input, reads, output, want int64
			floor                      bool
		}{
			{"observed", ``, `,"cache_write_tokens":0`, 2477, 0, 5, 20_016, false},
			{"persistent", `,"reasoning":{"effort":"disabled","summary":"auto"}`, `,"cache_write_tokens":0`, 9891, 0, 5, 79_328, false},
			{"reported writes", ``, `,"cache_write_tokens":4000`, 10000, 2000, 1000, 112_800, true},
			{"fast", `,"service_tier":"priority"`, `,"cache_write_tokens":0`, 2477, 0, 5, 40_032, false},
			{"cache hits at cutoff", ``, `,"cache_write_tokens":0`, 272000, 270000, 1000, 164_000, false},
			{"cache writes above cutoff", ``, `,"cache_write_tokens":1000`, 272001, 270000, 1000, 312_016, true},
			{"absent write count", ``, ``, 10000, 2000, 1000, 104_800, true},
		} {
			for _, ws := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/ws=%t", cat.name, tc.name, ws), func(t *testing.T) {
					observe := observeSpeedHTTP
					if ws {
						observe = observeSpeedWebSocket
					}
					body := `"model":"gpt-6.3-astra","input":"test"` + tc.settings
					resp := fmt.Sprintf(`{"id":"r","status":"completed","model":%q,"service_tier":"default","usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d%s},"output_tokens":%d,"total_tokens":%d}}`, model, tc.input, tc.reads, tc.writes, tc.output, tc.input+tc.output)
					rec := observe(t, route, body, resp, time.Now())
					s.finalizeMoney(&rec, route)
					assertPlanActualUnchanged(t, *rec.Money, "included")
					q := rec.Money.APIEquivalent
					if q == nil || q.Amount == nil {
						t.Fatalf("unpriced: %+v", q)
					}
					kind := "estimated"
					if tc.floor {
						kind = "estimated_floor"
					}
					if *q.Amount != tc.want || q.Kind != kind || q.Model != model || q.Rate == nil || q.Currency != "USD" {
						t.Fatalf("got %d micros %+v; want %d (%s)", *q.Amount, q, tc.want, kind)
					}
					if cat.body == astraCatalog && tc.name == "observed" && !strings.Contains(q.Source, "models.dev") {
						t.Fatalf("ignored current catalog: %s", q.Source)
					}
				})
			}
		}
	}
}

func TestAstraProxyDoesNotFillMissingWritePriceOrGuessTier(t *testing.T) {
	s := testService(t)
	s.pricing = proxyCatalog(t, strings.Replace(astraCatalog, `,"cache_write":10`, "", 1))
	route := Route{Name: "plan", Upstream: "https://chatgpt.com/backend-api/codex", Account: "fixture", Billing: "plan", Usage: "auto"}
	for _, tier := range []string{"default", "ultrafast"} {
		rec := observeSpeedWebSocket(t, route, `"model":"gpt-6.3-astra","service_tier":"`+tier+`"`, openAISpeedResponse("gpt-6.3-astra", "default", 10000, `,"cache_write_tokens":4000`), time.Now())
		s.finalizeMoney(&rec, route)
		if q := rec.Money.APIEquivalent; q == nil || q.Kind != "unpriced" || q.Amount != nil {
			t.Fatalf("guessed %s price: %+v", tier, q)
		}
	}
}
