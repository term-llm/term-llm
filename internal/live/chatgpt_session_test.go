package live

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Codex's V3/frameless protocol uses the V1 voice family. Its V2 default,
// marin, produces a misleading 403 "Voice session access denied" on this route.
func TestSessionJSONDefaultsToCodexV3Voice(t *testing.T) {
	payload, err := SessionJSON(config.LiveConfig{}, SessionOptions{})
	must.NoErr(t, err)
	var session sessionPayload
	must.NoErr(t, json.Unmarshal(payload, &session))
	if session.Model != "gpt-live-1.2-codex" || session.Audio.Output.Voice != "cove" {
		t.Fatalf("default V3 model/voice = %q/%q, want gpt-live-1.2-codex/cove", session.Model, session.Audio.Output.Voice)
	}
}

func TestResolvedInstructionsAppendsContextAfterDefaultOrCustomPrompt(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		opts       SessionOptions
		want       string
	}{
		{name: "default", opts: SessionOptions{Context: "facts"}, want: DefaultInstructions + "\n\nfacts"},
		{name: "configured", configured: "configured prompt", opts: SessionOptions{Context: "facts"}, want: "configured prompt\n\nfacts"},
		{name: "per-session", configured: "configured prompt", opts: SessionOptions{Instructions: "session prompt", Context: "facts"}, want: "session prompt\n\nfacts"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := resolvedInstructions(test.configured, test.opts); got != test.want {
				t.Fatalf("instructions = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSessionJSONVoiceFamily(t *testing.T) {
	voices := config.LiveChatGPTVoices()
	for _, voice := range append(voices, " cove ") {
		t.Run(voice, func(t *testing.T) {
			cfg := config.LiveConfig{ChatGPT: config.LiveChatGPTConfig{Voice: voice}}
			must.NoErr(t, must.ErrOf(SessionJSON(cfg, SessionOptions{})))
		})
	}
	for _, voice := range []string{"marin", "cedar", "alloy", "unknown"} {
		t.Run(voice, func(t *testing.T) {
			cfg := config.LiveConfig{ChatGPT: config.LiveChatGPTConfig{Voice: voice}}
			p := NewChatGPTProvider(cfg, func(context.Context, bool) (Auth, error) {
				t.Fatal("invalid voice must fail before accessing credentials or the network")
				return Auth{}, nil
			}, nil)
			_, err := p.Start(context.Background(), "offer", SessionOptions{})
			if err == nil || !strings.Contains(err.Error(), "live.chatgpt.voice") || !strings.Contains(err.Error(), "cove") {
				t.Fatalf("invalid voice error = %v", err)
			}
		})
	}
}

func TestLiveChatGPTVoicesReturnsCopyUsedByValidation(t *testing.T) {
	voices := config.LiveChatGPTVoices()
	if len(voices) == 0 {
		t.Fatal("supported voice list is empty")
	}
	first := voices[0]
	voices[0] = "mutated"
	if fresh := config.LiveChatGPTVoices(); fresh[0] != first {
		t.Fatalf("voice list mutation leaked: %v", fresh)
	}
	for _, voice := range config.LiveChatGPTVoices() {
		if err := (config.LiveChatGPTConfig{Voice: voice}).ValidateVoice(); err != nil {
			t.Fatalf("listed voice %q failed validation: %v", voice, err)
		}
	}
}

func TestLiveChatGPTVoicesIncludeGPTLive11Voices(t *testing.T) {
	// Wire IDs verified against the ChatGPT backend on 2026-10-16: each produced
	// audio and a transcript, while an unknown voice ended the session.
	for _, voice := range []string{
		"viola", "rio", "aube", "rivage", "sonna", "miko", "leher", "neer",
		"himari", "rindo", "haetsal", "hanul", "tinta", "arrullo", "bubbie",
	} {
		if err := (config.LiveChatGPTConfig{Voice: voice}).ValidateVoice(); err != nil {
			t.Errorf("GPT-Live-1.1 voice %q rejected: %v", voice, err)
		}
	}
}

func TestDefaultProviderUsesDirectChatGPT(t *testing.T) {
	for _, name := range []string{"", config.DefaultLiveProvider, config.LiveProviderChatGPT} {
		p, err := NewProvider(config.LiveConfig{Provider: name})
		must.NoErr(t, err)
		if _, ok := p.(*ChatGPTProvider); !ok {
			t.Fatalf("provider %q = %T, want direct ChatGPT without a Codex executable", name, p)
		}
		if p.Name() != config.LiveProviderChatGPT {
			t.Fatalf("provider name = %q", p.Name())
		}
	}
}

func TestChatGPTSeedsOnlyVoiceInstructionsWithoutHistory(t *testing.T) {
	for _, tc := range []struct{ name, configured, override, want string }{
		{"default", "", "", DefaultInstructions},
		{"configured", "  delegate recommendations  ", "  ", "delegate recommendations"},
		{"session", "configured prompt", "  speak briefly  ", "speak briefly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const context = "host facts and a client-supplied device hint"
			payload, err := SessionJSON(config.LiveConfig{Instructions: tc.configured}, SessionOptions{Instructions: tc.override, Context: context})
			must.NoErr(t, err)
			var session sessionPayload
			must.NoErr(t, json.Unmarshal(payload, &session))
			if session.Instructions != tc.want+"\n\n"+context {
				t.Fatalf("instructions = %q", session.Instructions)
			}
			if len(session.InitialItems) != 1 {
				t.Fatalf("got %d startup items, want only the voice prompt", len(session.InitialItems))
			}
			item := session.InitialItems[0]
			if item.Type != "message" || item.Role != "developer" || len(item.Content) != 1 || item.Content[0].Type != "input_text" || item.Content[0].Text != tc.want {
				t.Fatalf("unexpected startup item: %+v", item)
			}
		})
	}
}
