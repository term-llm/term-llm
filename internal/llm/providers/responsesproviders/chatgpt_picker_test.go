package responsesproviders

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatGPTListingKeepsServiceOrderNamesAndHiddenFlag(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	original := chatGPTHTTPClient
	t.Cleanup(func() { chatGPTHTTPClient = original })
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"models":[
			{"slug":"codex-auto-review","display_name":"Codex Auto Review","visibility":"hide","priority":11},
			{"slug":"gpt-6.1-sol","display_name":"GPT-6.1-Sol","visibility":"list","priority":6},
			{"slug":"gpt-6.1-terra","display_name":"GPT-6.1 Terra","visibility":"list","priority":5}
		]}`))}, nil
	})}
	p := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{AccessToken: "test", AccountID: "account", ExpiresAt: time.Now().Add(time.Hour).Unix()}, "")
	for _, source := range []string{"service", "saved list"} {
		models, err := p.ListModels(t.Context())
		must.NoErr(t, err, source)
		var got []string
		for _, model := range models {
			name := model.DisplayName
			if model.Hidden {
				name += " (hidden)"
			}
			got = append(got, name)
		}
		if want := []string{"GPT-6.1 Terra", "GPT-6.1 Sol", "Codex Auto Review (hidden)"}; !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", source, got, want)
		}
	}
}

func TestChatGPTModelName(t *testing.T) {
	for id, want := range map[string]string{
		"gpt-5":             "GPT-5",
		"gpt-5.1-codex-max": "GPT-5.1 Codex Max",
		"GPT-6.3-Astra":     "GPT-6.3 Astra",
		"GPT 5.5":           "GPT 5.5",
		"codex-auto-review": "codex-auto-review",
	} {
		if got := chatGPTModelName(id); got != want {
			t.Errorf("chatGPTModelName(%q) = %q, want %q", id, got, want)
		}
	}
}
