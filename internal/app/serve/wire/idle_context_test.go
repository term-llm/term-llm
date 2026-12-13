package wire

import (
	"encoding/json"
	"testing"
)

func TestIdleContextPolicyExactContract(t *testing.T) {
	for _, tc := range []struct {
		body string
		want *IdleContextPolicy
	}{
		{`{"idle_hours":1,"retain_turns":0,"retain_tokens":0}`, &IdleContextPolicy{IdleHours: 1}},
		{`{"idle_hours":168,"retain_turns":10,"retain_tokens":8000}`, &IdleContextPolicy{168, 10, 8000}},
		{`{"idle_hours":5,"retain_turns":0,"retain_tokens":900}`, &IdleContextPolicy{5, 0, 900}},
		{`{"idle_hours":5,"retain_turns":0,"retain_tokens":0,"extra":0}`, nil},
		{`{"idle_hours":5,"retain_turns":0,"retain_tokens":0,"retain_tokens":3}`, nil},
		{`{"IDLE_HOURS":5,"retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":0,"retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":169,"retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":1,"retain_turns":-1,"retain_tokens":0}`, nil},
		{`{"idle_hours":1,"retain_turns":11,"retain_tokens":0}`, nil},
		{`{"idle_hours":1,"retain_turns":0,"retain_tokens":-1}`, nil},
		{`{"idle_hours":1,"retain_turns":0,"retain_tokens":8001}`, nil},
		{`{"idle_hours":1.0,"retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":1e0,"retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":"1","retain_turns":0,"retain_tokens":0}`, nil},
		{`{"idle_hours":1,"retain_turns":null,"retain_tokens":0}`, nil},
		{`{"idle_hours":1,"retain_turns":0}`, nil},
		{`{"idle_hours":1,"retain_tokens":0}`, nil},
		{`{"retain_turns":0,"retain_tokens":0}`, nil},
		{`"just a hint"`, nil},
		{`null`, nil},
		{`[]`, nil},
		{"", nil},
	} {
		got := ParseIdleContextPolicy(json.RawMessage(tc.body))
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("parse %q: got %+v; want %+v", tc.body, got, tc.want)
		}
	}
}
