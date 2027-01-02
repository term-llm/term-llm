package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/signal"
)

const loginTimeout = 15 * time.Minute

type loginEvent struct {
	SchemaVersion           int    `json:"schema_version"`
	Type                    string `json:"type"`
	VerificationURL         string `json:"verification_url,omitempty"`
	VerificationURLComplete string `json:"verification_url_complete,omitempty"`
	UserCode                string `json:"user_code,omitempty"`
	ExpiresIn               int64  `json:"expires_in,omitempty"`
	AuthorizationURL        string `json:"authorization_url,omitempty"`
	ErrorCode               string `json:"error_code,omitempty"`
}

type loginFlow func(context.Context, func(responsesproviders.DeviceCodeEvent) error, func(string) error) error

// RunLoginJSON drives a single login with no terminal or browser interaction.
func RunLoginJSON(cmd *cli.Command, args []string) error {
	var login loginFlow
	if len(args) == 1 {
		switch strings.ToLower(args[0]) {
		case "chatgpt":
			login = responsesproviders.LoginChatGPT
		case "grok":
			login = func(ctx context.Context, device func(responsesproviders.DeviceCodeEvent) error, _ func(string) error) error {
				return responsesproviders.LoginGrokDevice(ctx, device)
			}
		}
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	if login == nil {
		return loginJSONError(enc, "invalid_provider")
	}
	ctx, stop := signal.NotifyContextWithParent(cmd.Context())
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	return runLoginJSON(ctx, enc, strings.ToLower(args[0]), login)
}

func runLoginJSON(ctx context.Context, enc *json.Encoder, provider string, login loginFlow) error {
	if err := ctx.Err(); err != nil {
		return loginJSONError(enc, oauthErrorCode(ctx, err))
	}
	dir, err := credentials.Dir()
	if err != nil {
		return loginJSONError(enc, "configuration_failed")
	}
	managed, err := managedProxy(provider)
	if err != nil {
		return loginJSONError(enc, "configuration_failed")
	}
	if managed != "" {
		return loginJSONError(enc, "managed_by_proxy")
	}
	if err := fileprivacy.MkdirAll(dir); err != nil {
		return loginJSONError(enc, "credential_save_failed")
	}
	// Separate from the credential writers' locks: never hold those while
	// waiting for a user. Serialize the two Mac login flows per store.
	unlock, err := filelock.TryLock(filepath.Join(dir, "auth-login.lock"))
	if err != nil {
		return loginJSONError(enc, "login_lock_unavailable")
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return loginJSONError(enc, oauthErrorCode(ctx, err))
	}
	return emitLogin(ctx, enc, login)
}

func emitLogin(ctx context.Context, enc *json.Encoder, login loginFlow) error {
	var writeFailed bool
	emit := func(event loginEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		event.SchemaVersion = 1
		err := enc.Encode(event)
		writeFailed = err != nil
		return err
	}
	err := login(ctx, func(code responsesproviders.DeviceCodeEvent) error {
		return emit(loginEvent{Type: "device_code",
			VerificationURL: code.VerificationURL, VerificationURLComplete: code.VerificationURLComplete,
			UserCode: code.UserCode, ExpiresIn: code.ExpiresIn,
		})
	}, func(url string) error {
		return emit(loginEvent{Type: "browser", AuthorizationURL: url})
	})
	if writeFailed {
		return errors.New("write auth event failed")
	}
	if err != nil {
		return loginJSONError(enc, oauthErrorCode(ctx, err))
	}
	if err := enc.Encode(loginEvent{SchemaVersion: 1, Type: "success"}); err != nil {
		return errors.New("write auth event failed")
	}
	return nil
}

func loginJSONError(enc *json.Encoder, code string) error {
	if err := enc.Encode(loginEvent{SchemaVersion: 1, Type: "error", ErrorCode: code}); err != nil {
		return errors.New("write auth event failed")
	}
	// Cobra's caller also writes the returned error to stderr. Only return a
	// fixed identifier here, never the upstream, config or persistence error.
	return fmt.Errorf("authentication failed (%s)", code)
}

func oauthErrorCode(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, oauth.ErrGrokAccessDenied), errors.Is(err, oauth.ErrChatGPTAccessDenied):
		return "access_denied"
	case errors.Is(err, oauth.ErrGrokDeviceCodeExpired):
		return "device_code_expired"
	case errors.Is(err, oauth.ErrChatGPTCallbackUnavailable):
		return "callback_unavailable"
	case errors.Is(err, responsesproviders.ErrOAuthCredentialSave):
		return "credential_save_failed"
	default:
		return "oauth_failed"
	}
}
