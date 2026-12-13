package forwardhttp

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestHeaderFilterStrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []string
		keep  []string
	}{
		{name: "compiled empty"},
		{name: "exact", rules: []string{"x-EdGe"}, keep: []string{"X-Edge-", "X-Edge-Trace", "x-edge-Two", "X-Edgeish"}},
		{name: "prefix", rules: []string{"X-edge-*"}, keep: []string{"X-Edge", "x-EDGE", "X-Edgeish"}},
		{name: "overlap", rules: []string{"X-Edge-*", "x-edge-trace", "x-edge-t*", "X-Edge"}, keep: []string{"X-Edgeish"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := http.Header{
				"X-Edge": {"a", "b"}, "x-EDGE": {"c"}, "X-Edge-": {"d"},
				"X-Edge-Trace": nil, "x-edge-Two": {"e"}, "X-Edgeish": {"f"},
				"CF-Aig-Metadata": {"application"}, "CDN-Loop": {"edge"}, "Via": {"1.1 hop"},
			}
			want := original.Clone()
			if len(tc.rules) != 0 {
				want = http.Header{
					"CF-Aig-Metadata": original["CF-Aig-Metadata"], "CDN-Loop": original["CDN-Loop"], "Via": original["Via"],
				}
				for _, name := range tc.keep {
					want[name] = original[name]
				}
			}
			f, err := CompileHeaderFilter(tc.rules)
			if err != nil {
				t.Fatal(err)
			}
			h := original.Clone()
			f.Strip(h)
			if !reflect.DeepEqual(h, want) {
				t.Fatalf("strip = %v, want %v", h, want)
			}
			var zero HeaderFilter
			zero.Strip(h)
			zero.Strip(nil)
			if !reflect.DeepEqual(h, want) {
				t.Fatalf("zero filter changed headers: %v", h)
			}
		})
	}
}

func TestHeaderFilterValidation(t *testing.T) {
	maxRules := make([]string, 32)
	for i := range maxRules {
		maxRules[i] = fmt.Sprintf("X-Test-%02d", i)
	}
	for _, tc := range []struct {
		name, want string
		rules      []string
	}{
		{name: "limit", rules: append(maxRules, "X-Last"), want: "at most 32 entries"},
		{name: "length", rules: []string{strings.Repeat("X", 129)}, want: "entry 1: at most 128 bytes"},
		{name: "case duplicate", rules: []string{"X-Proxy", "x-pROXY"}, want: "entry 2: duplicate"},
		{name: "prefix duplicate", rules: []string{"X-Proxy-*", "x-pROXY-*"}, want: "entry 2: duplicate"},
		{name: "Via exact", rules: []string{"X-Test", "vIa"}, want: "entry 2: cannot remove CDN-Loop or Via"},
		{name: "Via prefix", rules: []string{"V*"}, want: "entry 1: cannot remove CDN-Loop or Via"},
		{name: "CDN-Loop exact", rules: []string{"cDN-LOOP"}, want: "entry 1: cannot remove CDN-Loop or Via"},
		{name: "CDN-Loop prefix", rules: []string{"CDN-*"}, want: "entry 1: cannot remove CDN-Loop or Via"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileHeaderFilter(tc.rules)
			if err == nil || !strings.Contains(err.Error(), "strip_request_headers") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	for _, bad := range []string{"", " ", " X-Edge", "X-Edge ", "*", "X-*Edge", "X-Edge**", "X, Y", "X-Edge: mock-secret", "X-Edge\r\nmock-secret", "X-Édge"} {
		_, err := CompileHeaderFilter([]string{"X-First", bad})
		if err == nil || err.Error() != "strip_request_headers entry 2: use a name or a single trailing *" {
			t.Errorf("syntax error was not bounded and indexed: %v", err)
		}
	}
	for _, valid := range [][]string{maxRules, {strings.Repeat("X", 128), strings.Repeat("Y", 127) + "*"}, {"Via-New", "CDN-Loop-*", "+Custom", "Authorization", "Cookie"}} {
		if _, err := CompileHeaderFilter(valid); err != nil {
			t.Errorf("valid rules rejected: %v", err)
		}
	}
}

func TestHeaderFilterASCIIAndImmutableRules(t *testing.T) {
	rules := []string{"X-KEY", "X-Edge-*"}
	f, err := CompileHeaderFilter(rules)
	if err != nil {
		t.Fatal(err)
	}
	if rules[0] != "X-KEY" || rules[1] != "X-Edge-*" {
		t.Fatalf("compilation changed rule spelling: %v", rules)
	}
	rules[0], rules[1] = "X-New", "X-Other-*"
	// The Kelvin sign folds to K under Unicode case folding, but is not ASCII.
	h := http.Header{"x-KEY": {"drop"}, "X-\u212Aey": {"keep"}, "X-Edge-Trace": {"drop"}, "X-New": {"keep"}}
	f.Strip(h)
	if want := (http.Header{"X-\u212Aey": {"keep"}, "X-New": {"keep"}}); !reflect.DeepEqual(h, want) {
		t.Fatalf("strip = %v, want %v", h, want)
	}
}
