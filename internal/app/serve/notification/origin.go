package notification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/shell"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// Endpoints is the stateless notification HTTP component. Response-run and
// interrupt-state ownership deliberately remains with the serve kernel.
type Endpoints struct{}

// Host supplies durable storage and authenticated subscription/response identity.
type Host interface {
	NotificationStore() session.Store
	ValidateCompletionPushTarget(context.Context, string) (string, error)
	NotificationPreviousResponse(context.Context, string) (string, bool)
}

const (
	pushSubscriptionHeader = "X-Term-LLM-Push-Subscription-ID"
	VersionHeader          = "X-Term-LLM-Notification-Version"
	WindowHeader           = "X-Term-LLM-Window-ID"
	DocumentHeader         = "X-Term-LLM-Document-ID"
	SourceHeader           = "X-Term-LLM-Notification-Source"
)

// Origin is attribution only. Durable admission additionally checks
// the authenticated document/subscription binding; unknown clients fail closed.
func (s *Endpoints) Origin(host Host, r *http.Request, firstParty bool) session.NotificationOrigin {
	if r == nil || r.Header.Get(VersionHeader) != "2" || !firstParty {
		return session.NotificationOrigin{}
	}
	origin := session.NotificationOrigin{
		SubscriptionID: strings.TrimSpace(r.Header.Get(pushSubscriptionHeader)),
		WindowID:       strings.TrimSpace(r.Header.Get(WindowHeader)),
		DocumentID:     strings.TrimSpace(r.Header.Get(DocumentHeader)),
		Source:         strings.TrimSuffix(strings.TrimSpace(r.Header.Get(SourceHeader)), "/"),
	}
	if !ValidSource(origin.Source) {
		return session.NotificationOrigin{}
	}
	if origin.SubscriptionID == "" || !validID(origin.WindowID) || !validID(origin.DocumentID) || len(origin.SubscriptionID) > 100 || len(origin.Source) > 256 {
		return session.NotificationOrigin{}
	}
	if _, err := host.ValidateCompletionPushTarget(r.Context(), origin.SubscriptionID); err != nil {
		return session.NotificationOrigin{}
	}
	return origin
}

func ValidSource(value string) bool {
	if len(value) == 0 || len(value) > 256 || strings.ContainsAny(value, "?#") || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") {
		return false
	}
	u, err := url.ParseRequestURI(value)
	return err == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == path.Clean(u.Path) && !strings.ContainsAny(u.Path, "\\\\\x00")
}

func validID(value string) bool {
	if len(value) < 8 || len(value) > 100 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *Endpoints) TurnAdmission(host Host, ctx context.Context, messages []core.Message, previous string) *session.NotificationTurnAdmission {
	admission := &session.NotificationTurnAdmission{PreviousResponseID: previous}
	for _, msg := range messages {
		if msg.Role == core.RoleUser && !core.IsGoalSteeringMessage(msg) && !core.IsStallGuardNudgeMessage(msg) {
			admission.Human = true
		}
	}
	if !admission.Human {
		// Tool-only input is eligible solely through a validated pending predecessor.
		for _, msg := range messages {
			if msg.Role != core.RoleTool {
				return nil
			}
			for _, part := range msg.Parts {
				if part.ToolResult != nil {
					admission.ClientResultIDs = append(admission.ClientResultIDs, part.ToolResult.ID)
				}
			}
		}
		resolved, ok := host.NotificationPreviousResponse(ctx, previous)
		if !ok {
			return nil
		}
		admission.PreviousResponseID = resolved
		if previous == "" {
			return nil
		}
	} else if origin, ok := session.NotificationOriginFromContext(ctx); ok {
		admission.Origin = origin
	}
	return admission
}

func (s *Endpoints) HandlePresence(host Host, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	store, ok := session.AsNotificationDeliveryStore(host.NotificationStore())
	if !ok {
		wire.WriteOpenAIError(w, http.StatusServiceUnavailable, "unsupported_error", "notification ownership unavailable")
		return
	}
	var presence session.NotificationPresence
	if err := wire.DecodeJSONBody(r, &presence); err != nil || !shell.SameOriginRequest(r) || !ValidSource(presence.Source) || presence.Version != 2 || !validID(presence.WindowID) || !validID(presence.DocumentID) || len(presence.SubscriptionID) > 100 || presence.Sequence <= 0 {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid notification presence")
		return
	}
	if _, err := host.ValidateCompletionPushTarget(r.Context(), presence.SubscriptionID); err != nil {
		wire.WriteOpenAIError(w, http.StatusConflict, "notification_origin_conflict", "notification enrollment changed")
		return
	}
	if err := store.UpdateNotificationPresence(r.Context(), presence); err != nil {
		status := http.StatusConflict
		if errors.Is(err, context.Canceled) {
			status = http.StatusRequestTimeout
		}
		wire.WriteOpenAIError(w, status, "notification_origin_conflict", "notification document binding changed")
		return
	}
	wire.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "version": 2})
}

// Include immutable human origin in idempotency admission without turning a
// reload's fresh document incarnation into a different user request.
func RequestFingerprint(r *http.Request, fingerprint string) string {
	if fingerprint == "" || r.Header.Get(VersionHeader) != "2" {
		return fingerprint
	}
	sum := sha256.Sum256([]byte(fingerprint + "\x00" + r.Header.Get(WindowHeader) + "\x00" + r.Header.Get(pushSubscriptionHeader) + "\x00" + r.Header.Get(SourceHeader)))
	return hex.EncodeToString(sum[:])
}
