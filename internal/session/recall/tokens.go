package recall

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// References survive restarts. They address a row in either the bound chat
// (empty s) or a named chat. The reader always checks access separately.
type reference struct {
	SessionID string `json:"s,omitempty"`
	ID        int64  `json:"i"`
	Offset    int    `json:"o,omitempty"`
	Digest    string `json:"d"`
}

var encoding = base64.RawURLEncoding.Strict()

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return encoding.EncodeToString(sum[:12])
}

func makeRef(sessionID string, m row, text string, offset int) string {
	data, _ := json.Marshal(reference{sessionID, m.ID, offset, digest(text)})
	return "r_" + encoding.EncodeToString(data)
}

func parseRef(s string) (reference, bool) {
	var ref reference
	value, ok := strings.CutPrefix(s, "r_")
	if !ok || len(value) > 4096 {
		return ref, false
	}
	data, err := encoding.DecodeString(value)
	return ref, err == nil && json.Unmarshal(data, &ref) == nil && ref.ID > 0 && ref.Offset >= 0 && ref.Digest != ""
}

func (r reference) matches(m row, text string) bool {
	return r.ID == m.ID && r.Offset >= 0 && r.Offset < len(text) && utf8.RuneStart(text[r.Offset]) && r.Digest == digest(text)
}

const (
	cursorPrefix   = "c_"
	cursorMACBytes = 16
)

// Send only the 128-bit MAC as the handle. Paging state (never message
// bodies or authority) stays in process and expires on eviction or restart.
var cursorStates = newPagingCache[string, []byte](4096)

// Page fitting tries multiple continuations. Publish only the ones returned
// to the caller so discarded candidates can't evict useful cursors.
type pendingCursor struct {
	token string
	data  []byte
}

func (c pendingCursor) publish() {
	if c.token != "" {
		cursorStates.put(c.token, c.data)
	}
}

var cursorKey = newCursorKey()

func newCursorKey() []byte {
	k := make([]byte, 32)
	rand.Read(k)
	return k
}

func cursorToken(a Access, tool string, data []byte) string {
	h := hmac.New(sha256.New, cursorKey)
	prefix, _ := json.Marshal([]string{a.StoreIdentity, tool, a.SessionID})
	h.Write(prefix)
	h.Write(data)
	return cursorPrefix + encoding.EncodeToString(h.Sum(nil)[:cursorMACBytes])
}

func encodeCursor(a Access, tool string, state any) pendingCursor {
	data, err := json.Marshal(state)
	if err != nil {
		return pendingCursor{}
	}
	return pendingCursor{token: cursorToken(a, tool, data), data: data}
}

func decodeCursor(a Access, tool, token string, dst any) bool {
	if len(token) != len(cursorPrefix)+encoding.EncodedLen(cursorMACBytes) || !strings.HasPrefix(token, cursorPrefix) {
		return false
	}
	data := cursorStates.getIf(token, func(data []byte) bool {
		return hmac.Equal([]byte(token), []byte(cursorToken(a, tool, data)))
	})
	return data != nil && json.Unmarshal(data, dst) == nil
}
