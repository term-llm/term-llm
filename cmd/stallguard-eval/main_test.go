package main

import (
	"io"
	"strings"
	"testing"
)

func TestClassifyRequiresConsentAndLabels(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"classify"}, "--send"},
		{[]string{"classify", "--send"}, "row 2: set label"},
	} {
		const batch = `{"label":"complete","final_text":"Done.","tools_this_run":1}
{"label":"","next_continue":true,"final_text":"Next.","tools_this_run":1}`
		err := run(t.Context(), tc.args, strings.NewReader(batch), io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: got %v, want %q", tc.args, err, tc.want)
		}
	}
}
