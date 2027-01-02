package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLoginJSONRequiresExplicitSupportedProvider(t *testing.T) {
	for _, args := range [][]string{nil, {"copilot"}, {"grok", "chatgpt"}, {"sensitive-input"}} {
		var out bytes.Buffer
		cmd := &cli.Command{}
		cmd.SetOut(&out)
		err := RunLoginJSON(cmd, args)
		assertLoginError(t, out.String(), err, "invalid_provider")
	}
}

func TestLoginJSONWireFormat(t *testing.T) {
	var out bytes.Buffer
	err := emitLogin(context.Background(), json.NewEncoder(&out), func(_ context.Context, emit func(responsesproviders.DeviceCodeEvent) error, _ func(string) error) error {
		if err := emit(responsesproviders.DeviceCodeEvent{
			VerificationURL: "https://accounts.x.ai/device", VerificationURLComplete: "https://accounts.x.ai/device?code=ABCD",
			UserCode: "ABCD", ExpiresIn: 600,
		}); err != nil {
			return err
		}
		if !strings.HasSuffix(out.String(), "\n") || !strings.Contains(out.String(), `"type":"device_code"`) {
			t.Fatalf("device event was not streamed before completing OAuth: %q", out.String())
		}
		return nil
	})
	const want = `{"schema_version":1,"type":"device_code","verification_url":"https://accounts.x.ai/device","verification_url_complete":"https://accounts.x.ai/device?code=ABCD","user_code":"ABCD","expires_in":600}` + "\n" +
		`{"schema_version":1,"type":"success"}` + "\n"
	if err != nil || out.String() != want {
		t.Fatalf("stdout=%q err=%v", out.String(), err)
	}
}

func TestLoginJSONFailuresAreSanitized(t *testing.T) {
	for _, tc := range []struct {
		code  string
		cause error
	}{
		{"oauth_failed", errors.New("sensitive-input")},
		{"cancelled", context.Canceled},
		{"access_denied", oauth.ErrGrokAccessDenied},
		{"device_code_expired", oauth.ErrGrokDeviceCodeExpired},
		{"callback_unavailable", oauth.ErrChatGPTCallbackUnavailable},
		{"access_denied", oauth.ErrChatGPTAccessDenied},
		{"deadline_exceeded", context.DeadlineExceeded},
		{"credential_save_failed", responsesproviders.ErrOAuthCredentialSave},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var out bytes.Buffer
			err := emitLogin(context.Background(), json.NewEncoder(&out), func(context.Context, func(responsesproviders.DeviceCodeEvent) error, func(string) error) error {
				return fmt.Errorf("sensitive-input: %w", tc.cause)
			})
			assertLoginError(t, out.String(), err, tc.code)
		})
	}
}

func TestLoginJSONCancellationAndDeadline(t *testing.T) {
	isolateGrokCmdTestEnv(t)
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	err := runLoginJSON(ctx, json.NewEncoder(&out), "chatgpt", func(ctx context.Context, emit func(responsesproviders.DeviceCodeEvent) error, _ func(string) error) error {
		if err := emit(responsesproviders.DeviceCodeEvent{VerificationURL: "https://auth.openai.com/codex/device", UserCode: "ABCD"}); err != nil {
			return err
		}
		cancel()
		return ctx.Err()
	})
	lines := strings.SplitN(out.String(), "\n", 2)
	const device = `{"schema_version":1,"type":"device_code","verification_url":"https://auth.openai.com/codex/device","user_code":"ABCD"}`
	if len(lines) != 2 || lines[0] != device {
		t.Fatalf("stdout=%q", out.String())
	}
	assertLoginError(t, lines[1], err, "cancelled")
	unlock, err := filelock.TryLock(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "auth-login.lock"))
	must.NoErr(t, err, "cancelled login did not release lock")
	defer unlock()

	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	out.Reset()
	err = runLoginJSON(ctx, json.NewEncoder(&out), "grok", unexpectedLogin(t))
	assertLoginError(t, out.String(), err, "deadline_exceeded")
}

func TestLoginJSONManagedProxyGuard(t *testing.T) {
	isolateGrokCmdTestEnv(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"revision":1,"providers":[]}`))
	}))
	defer proxy.Close()
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	must.NoErr(t, os.MkdirAll(dir, 0o700))
	config := fmt.Sprintf("proxy:\n  url: %s\n  token: sensitive-input-12345678\n  providers: [chatgpt]\n", proxy.URL)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o600))
	var out bytes.Buffer
	err := runLoginJSON(context.Background(), json.NewEncoder(&out), "chatgpt", unexpectedLogin(t))
	assertLoginError(t, out.String(), err, "managed_by_proxy")
}

func TestLoginJSONSerializesProviders(t *testing.T) {
	isolateGrokCmdTestEnv(t)
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", "")
	var first, second bytes.Buffer
	must.NoErr(t, runLoginJSON(context.Background(), json.NewEncoder(&first), "chatgpt", func(context.Context, func(responsesproviders.DeviceCodeEvent) error, func(string) error) error {
		err := runLoginJSON(context.Background(), json.NewEncoder(&second), "grok", unexpectedLogin(t))
		assertLoginError(t, second.String(), err, "login_lock_unavailable")
		return nil
	}))
}

func unexpectedLogin(t *testing.T) loginFlow {
	t.Helper()
	return func(context.Context, func(responsesproviders.DeviceCodeEvent) error, func(string) error) error {
		t.Fatal("OAuth started unexpectedly")
		return nil
	}
}

func assertLoginError(t *testing.T, out string, err error, code string) {
	t.Helper()
	want := fmt.Sprintf("{\"schema_version\":1,\"type\":\"error\",\"error_code\":%q}\n", code)
	if err == nil || strings.Contains(err.Error(), "sensitive-input") || out != want {
		t.Fatalf("stdout=%q err=%v, want error event %q and sanitized nonnil error", out, err, want)
	}
}

func TestLoginJSONBrowserWireFormat(t *testing.T) {
	var out bytes.Buffer
	err := emitLogin(context.Background(), json.NewEncoder(&out), func(_ context.Context, _ func(responsesproviders.DeviceCodeEvent) error, browser func(string) error) error {
		return browser("https://auth.openai.com/oauth/authorize?state=fixture")
	})
	const want = `{"schema_version":1,"type":"browser","authorization_url":"https://auth.openai.com/oauth/authorize?state=fixture"}` + "\n" +
		`{"schema_version":1,"type":"success"}` + "\n"
	if err != nil || out.String() != want {
		t.Fatalf("stdout=%q err=%v", out.String(), err)
	}
}
