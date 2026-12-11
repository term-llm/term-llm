package usagetap

import (
	"net/http"
	"strings"
	"testing"
)

const (
	copilotTestRoot         = "https://api.business.githubcopilot.com"
	copilotChatZero         = `{"model":"gemini-4-neon","usage":{"completion_tokens":0,"prompt_tokens":0,"total_tokens":0,"reasoning_tokens":0},"copilot_usage":{"token_details":[],"total_nano_aiu":0}}`
	copilotChatPayload      = `{"choices":[{"finish_reason":"stop","index":0,"delta":{"content":null,"role":"assistant","reasoning_opaque":"..."}}],"created":1796622510,"id":"q0gW...","usage":{"completion_tokens":47,"prompt_tokens":308,"prompt_tokens_details":{"cached_tokens":0},"total_tokens":355,"reasoning_tokens":45},"model":"gemini-4-neon","copilot_usage":{"token_details":[{"batch_size":1000000,"cost_per_batch":300000000000,"model":"gemini-4-neon","token_count":308,"token_type":"input"},{"batch_size":1000000,"cost_per_batch":15000000000,"model":"gemini-4-neon","token_count":0,"token_type":"cache_read"},{"batch_size":1000000,"cost_per_batch":0,"model":"gemini-4-neon","token_count":0,"token_type":"cache_write"},{"batch_size":1000000,"cost_per_batch":1500000000000,"model":"gemini-4-neon","token_count":47,"token_type":"output"}],"total_nano_aiu":162900000}}`
	copilotResponsesPayload = `{"copilot_usage":{"token_details":[{"batch_size":1000000,"cost_per_batch":200000000000,"model":"grok-4.7","token_count":348,"token_type":"input"},{"batch_size":1000000,"cost_per_batch":50000000000,"model":"grok-4.7","token_count":1408,"token_type":"cache_read"},{"batch_size":1000000,"cost_per_batch":600000000000,"model":"grok-4.7","token_count":23,"token_type":"output"}],"total_nano_aiu":153800000},"response":{"model":"grok-4.7","status":"completed","usage":{"input_tokens":1756,"input_tokens_details":{"cached_tokens":1408},"output_tokens":23,"output_tokens_details":{"reasoning_tokens":22},"total_tokens":1779}},"sequence_number":10,"type":"response.completed"}`
)

func copilotTestResponse(t *testing.T, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}}
}

func copilotSSE(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

func TestCopilotReportedSSE(t *testing.T) {
	for _, tc := range []struct {
		path, stream string
		protocol     Protocol
		want         Usage
		nanoAIU      int64
	}{
		{"/chat/completions", copilotSSE(copilotChatZero, copilotChatPayload, `{"usage":null,"copilot_usage":{}}`, "[DONE]"), ChatCompletions,
			Usage{Model: "gemini-4-neon", Input: 308, CachedInput: 0, CacheWrite: -1, Output: 47, Reasoning: 45, Total: 355, Source: Reported, Turns: 1}, 162900000},
		{"/responses", copilotSSE(strings.Replace(copilotResponsesPayload, "153800000", "200000000", 1), copilotResponsesPayload, `{"type":"response.output_text.delta","copilot_usage":{"total_nano_aiu":0}}`), Responses,
			Usage{Model: "grok-4.7", Input: 1756, CachedInput: 1408, CacheWrite: -1, Output: 23, Reasoning: 22, Total: 1779, Source: Reported, Turns: 1}, 153800000},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			tap, protocol := ForHTTPResponse(copilotTestRoot, true, copilotTestResponse(t, copilotTestRoot+tc.path))
			if protocol != tc.protocol {
				t.Fatalf("protocol = %q, want %q", protocol, tc.protocol)
			}
			for pos := 0; pos < len(tc.stream); pos += 7 {
				tap.Feed([]byte(tc.stream[pos:min(pos+7, len(tc.stream))]))
			}
			if tap.(*Parser).Snapshot().CopilotNanoAIU != nil {
				t.Fatal("published before transport completed")
			}
			got := tap.Finish(true)
			if n := got.CopilotNanoAIU; n == nil || *n != tc.nanoAIU {
				t.Fatalf("nano-AIU = %v, want %d", n, tc.nanoAIU)
			}
			got.CopilotNanoAIU = nil
			if got != tc.want {
				t.Fatalf("usage = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCopilotChargeOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, root, url string
		change          func(*http.Response)
		trusted         bool
	}{
		{"legacy", "https://api.githubcopilot.com", "https://api.githubcopilot.com/chat/completions", nil, true},
		{"individual", "https://api.individual.githubcopilot.com", "https://api.individual.githubcopilot.com/chat/completions", nil, true},
		{"business", copilotTestRoot + ":443/", copilotTestRoot + ":443/chat/completions", nil, true},
		{"enterprise", "https://api.enterprise.githubcopilot.com", "https://api.enterprise.githubcopilot.com/chat/completions", nil, true},
		{"lookalike", copilotTestRoot + ".example", copilotTestRoot + ".example/chat/completions", nil, false},
		{"custom port", copilotTestRoot + ":9443", copilotTestRoot + ":9443/chat/completions", nil, false},
		{"http", "http://api.business.githubcopilot.com", "http://api.business.githubcopilot.com/chat/completions", nil, false},
		{"nonroot upstream", copilotTestRoot + "/v1", copilotTestRoot + "/chat/completions", nil, false},
		{"nonofficial path", copilotTestRoot, copilotTestRoot + "/v1/chat/completions", nil, false},
		{"escaped path", copilotTestRoot, copilotTestRoot + "/ch%61t/completions", nil, false},
		{"different origin", copilotTestRoot, "https://api.githubcopilot.com/chat/completions", nil, false},
		{"different authority", copilotTestRoot, copilotTestRoot + "/chat/completions", func(r *http.Response) { r.Request.Host = "example.org" }, false},
		{"GET", copilotTestRoot, copilotTestRoot + "/chat/completions", func(r *http.Response) { r.Request.Method = http.MethodGet }, false},
		{"non-2xx", copilotTestRoot, copilotTestRoot + "/chat/completions", func(r *http.Response) { r.StatusCode = 403 }, false},
		{"uncompressed", copilotTestRoot, copilotTestRoot + "/chat/completions", func(r *http.Response) { r.Uncompressed = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := copilotTestResponse(t, tc.url)
			if tc.change != nil {
				tc.change(resp)
			}
			tap, _ := ForHTTPResponse(tc.root, true, resp)
			tap.Feed([]byte(copilotSSE(copilotChatZero, "[DONE]")))
			u := tap.Finish(true)
			if n := u.CopilotNanoAIU; (n != nil) != tc.trusted || (n != nil && *n != 0) {
				t.Fatalf("unexpected Copilot observation: %+v", u)
			}
			if u.Source != Reported || u.Reasoning != 0 {
				t.Fatalf("origin gate changed token accounting: %+v", u)
			}
		})
	}
}

func TestCopilotChargeRejectsInvalidReplacement(t *testing.T) {
	for _, data := range []string{
		`{"copilot_usage":{"total_nano_aiu":-1}}`,
		`{"copilot_usage":{"total_nano_aiu":1.25}}`,
		`{"copilot_usage":{"total_nano_aiu":"0"}}`,
		`{"copilot_usage":{"total_nano_aiu":null}}`,
		`{"copilot_usage":{"total_nano_aiu":9223372036854775808}}`,
		`{"copilot_usage":{"total_nano_aiu":1,"\u0074otal_nano_aiu":2}}`,
		`{"copilot_usage":{"total_nano_aiu":1},"\u0063opilot_usage":{"total_nano_aiu":2}}`,
	} {
		t.Run(data, func(t *testing.T) {
			tap, _ := ForHTTPResponse(copilotTestRoot, true, copilotTestResponse(t, copilotTestRoot+"/chat/completions"))
			tap.Feed([]byte(copilotSSE(copilotChatZero, data, "[DONE]")))
			if got := tap.Finish(true); got.CopilotNanoAIU != nil || got.Source != Reported {
				t.Fatalf("invalid replacement should invalidate metering but not token counts: %+v", got)
			}
		})
	}
}

func TestCopilotChargeRequiresCompleteStream(t *testing.T) {
	for _, tc := range []struct {
		name, path, data string
		complete         bool
	}{
		{"partial chat", "/chat/completions", copilotSSE(copilotChatPayload, "[DONE]"), false},
		{"partial responses", "/responses", copilotSSE(copilotResponsesPayload), false},
		{"incomplete response", "/responses", copilotSSE(strings.Replace(copilotResponsesPayload, "response.completed", "response.incomplete", 1)), true},
		{"malformed event", "/chat/completions", copilotSSE("{", copilotChatPayload, "[DONE]"), true},
		{"event after DONE", "/chat/completions", copilotSSE(copilotChatPayload, "[DONE]", copilotChatZero), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tap, _ := ForHTTPResponse(copilotTestRoot, true, copilotTestResponse(t, copilotTestRoot+tc.path))
			tap.Feed([]byte(tc.data))
			if got := tap.Finish(tc.complete); got.CopilotNanoAIU != nil {
				t.Fatalf("invalid metering was reported: %+v", got)
			}
		})
	}
}

func TestChatReasoningFallback(t *testing.T) {
	for _, tc := range []struct {
		usage  string
		want   int64
		source Source
	}{
		{`"reasoning_tokens":45`, 45, Reported},
		{`"reasoning_tokens":45,"completion_tokens_details":{"reasoning_tokens":0}`, 0, Reported},
		{`"reasoning_tokens":"invalid","completion_tokens_details":{"reasoning_tokens":2}`, 2, Reported},
		{`"reasoning_tokens":45,"completion_tokens_details":{"reasoning_tokens":null}`, -1, Unknown},
		{`"reasoning_tokens":"invalid"`, -1, Unknown},
	} {
		t.Run(tc.usage, func(t *testing.T) {
			p := New(ChatCompletions, SSE)
			p.Feed([]byte(copilotSSE(`{"usage":{"completion_tokens":47,` + tc.usage + `}}`)))
			if got := p.Finish(true); got.Output != 47 || got.Reasoning != tc.want || got.Source != tc.source {
				t.Fatalf("unexpected reasoning breakdown: %+v", got)
			}
		})
	}
}
