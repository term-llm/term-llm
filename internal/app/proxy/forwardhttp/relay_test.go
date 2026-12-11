package forwardhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRelayStripsUnfilledManagedSlotsByName(t *testing.T) {
	policy := RelayHeaders{Auth: "X-Local", Slots: []string{"X-Slot"}, Fixed: http.Header{"X-Fixed": {"fixed"}}}
	for _, h := range []http.Header{
		{"x-sLoT": {"supplied"}, "x-fIxEd": {"supplied"}, "x-lOcAl": {"token"}, "X-Keep": {"keep"}},
		{"X-Slot": nil, "X-Fixed": nil, "X-Local": nil, "X-Keep": nil},
	} {
		policy.Strip(h)
		if _, keep := h["X-Keep"]; !keep || len(h) != 1 {
			t.Fatalf("unexpected stripped headers: %v", h)
		}
	}
}

func TestRelaySuppressesInformationalHeaders(t *testing.T) {
	out := httptest.NewRecorder()
	w := IsolateRelayResponse(out)
	w.Header().Set("Link", "</_proxy/>; rel=preload")
	w.WriteHeader(103)
	w.Header().Del("Link") // ReverseProxy clears the informational header block.
	w.Header()["content-security-policy"] = []string{"default-src *"}
	w.WriteHeader(201)
	if out.Code != 201 || out.Header().Get("Content-Security-Policy") != "sandbox" || len(out.Header()) != 3 {
		t.Fatalf("wrong final response: %d, %v", out.Code, out.Header())
	}
}
