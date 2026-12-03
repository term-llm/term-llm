package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/term-llm/term-llm/internal/llm/core"
)

var errUnsafeSessionID = errors.New("new session ID must not contain path separators or control characters, or be . or ..")

func sessionIDErrorResponse(err error) (int, string, string) {
	if errors.Is(err, errUnsafeSessionID) {
		return http.StatusBadRequest, "invalid_request_error", err.Error()
	}
	return http.StatusInternalServerError, "server_error", "failed to look up session ID"
}

// validateRequestSessionID prevents API clients from creating identities that
// cannot be addressed as a single URL path segment. Existing sessions retain
// their identity and can be addressed by their durable session number instead.
func (s *serveServer) validateRequestSessionID(ctx context.Context, id string) error {
	if id != "." && id != ".." && !strings.ContainsAny(id, `/\`) && strings.IndexFunc(id, unicode.IsControl) < 0 {
		return nil
	}
	if s.store != nil {
		existing, err := s.store.Get(ctx, id)
		if err != nil {
			return fmt.Errorf("look up session ID: %w", err)
		}
		if existing != nil {
			return nil
		}
	}
	return errUnsafeSessionID
}

// resolveSessionPathID is shared by both session API namespaces so numeric
// routes address the same persisted identity, including legacy IDs with slashes.
func (s *serveServer) resolveSessionPathID(ctx context.Context, id string) (string, error) {
	if number, err := strconv.ParseInt(id, 10, 64); err == nil && number > 0 && s.store != nil {
		sess, err := s.store.GetByNumber(ctx, number)
		if err != nil {
			return "", fmt.Errorf("resolve session number: %w", err)
		}
		if sess == nil {
			return "", fmt.Errorf("session number %d not found", number)
		}
		return sess.ID, nil
	}
	return id, nil
}

// sessionHasConversation reports whether a persisted session already holds a
// user or assistant message. Unknown sessions and bare system prompts do not.
func (s *serveServer) sessionHasConversation(ctx context.Context, id string) (bool, error) {
	if s.store == nil {
		return false, nil
	}
	messages, err := s.store.GetMessages(ctx, id, 0, 0)
	if err != nil {
		return false, err
	}
	for _, message := range messages {
		if message.Role == core.RoleUser || message.Role == core.RoleAssistant {
			return true, nil
		}
	}
	return false, nil
}

// replaceHistoryRequested reports whether the caller explicitly asked for a
// request without previous_response_id to replace the session's conversation.
func replaceHistoryRequested(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(requestReplaceHistoryHeader)), "true")
}

// rejectHistoryReplace answers 409 when a request that would replace history
// targets a session that already has a conversation. Replacing deletes every
// persisted message, so a client that merely lost its previous_response_id must
// not trigger it unasked. It reports whether the request was answered.
func (s *serveServer) rejectHistoryReplace(w http.ResponseWriter, ctx context.Context, sessionID string) bool {
	hasConversation, err := s.sessionHasConversation(ctx, sessionID)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to look up session")
		return true
	}
	if hasConversation {
		writeOpenAIError(w, http.StatusConflict, "conflict_error",
			fmt.Sprintf("session %q already has messages; send previous_response_id to continue it, or set %s: true to replace it", sessionID, requestReplaceHistoryHeader))
	}
	return hasConversation
}
