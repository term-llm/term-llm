package pricing

import (
	"math"
	"testing"
)

func TestReportedCopilotRoundsOnce(t *testing.T) {
	for _, tc := range []struct{ nanoAIU, micros int64 }{
		{0, 0},
		{1, 1},
		{162900000, 1629},
		{162900001, 1630},
		{math.MaxInt64, 92233720368548},
	} {
		money := ReportedCopilot(MoneyInput{Billing: "pay_as_you_go"}, &tc.nanoAIU, 1)
		if money == nil || money.Kind != "charged" || money.Amount == nil || *money.Amount != tc.micros {
			t.Errorf("%d nano-AIU: got %+v, want %d micros", tc.nanoAIU, money, tc.micros)
		}
	}
}
