package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

const (
	readConversation = "conversation"
	readPrompts      = "prompts"
	readTools        = "tools"
)

type readKey struct {
	Sequence int   `json:"s"`
	ID       int64 `json:"i"`
	Part     int   `json:"p,omitempty"`
}

type readCursor struct {
	SessionID string  `json:"s,omitempty"` // empty for current
	Key       readKey `json:"k"`
	Offset    int     `json:"o,omitempty"` // byte offset for text; 0 or 1 for an indivisible item
	Digest    string  `json:"d"`
	View      string  `json:"v"`
	Limit     int     `json:"l"`
	Backward  bool    `json:"b,omitempty"`
}

type readReply struct {
	Scope     string     `json:"scope"`
	SessionID string     `json:"session_id,omitempty"`
	View      string     `json:"view"`
	Items     []readItem `json:"items"`
	Older     string     `json:"older,omitempty"`
	Newer     string     `json:"newer,omitempty"`
	Partial   bool       `json:"partial,omitempty"`
	Hint      string     `json:"hint,omitempty"`
}

type readItem struct {
	Ref              string `json:"ref,omitempty"`
	Role             string `json:"role,omitempty"`
	Time             string `json:"time"`
	Text             string `json:"text,omitempty"`
	Chars            *int   `json:"chars,omitempty"`
	Preview          string `json:"preview,omitempty"`
	Tool             string `json:"tool,omitempty"`
	Status           string `json:"status,omitempty"`
	Clipped          bool   `json:"clipped,omitempty"`
	Redacted         bool   `json:"redacted,omitempty"`
	BeforeCompaction bool   `json:"before_compaction,omitempty"`
	CutBefore        bool   `json:"cut_before,omitempty"`
	CutAfter         bool   `json:"cut_after,omitempty"`
}

type readEntry struct {
	key    readKey
	item   readItem
	digest string
	callID string
}

func (e readEntry) extent() int {
	if e.item.Text != "" {
		return len(e.item.Text)
	}
	return 1
}

func (e readEntry) validOffset(off int) bool {
	return off >= 0 && off <= e.extent() && (e.item.Text == "" || off == e.extent() || utf8.RuneStart(e.item.Text[off]))
}

type readRequest struct {
	readCursor
	at     string
	ref    reference
	cursor bool
}

func readLimits(view string) (def, max int) {
	switch view {
	case readConversation, readTools:
		return 7, 20
	case readPrompts:
		return 40, 50
	default:
		return 0, 0
	}
}

func parseReadRequest(a Access, req Request) (readRequest, json.RawMessage) {
	if req.Scope != "" || req.Query != "" || req.Role != "" {
		return readRequest{}, problem("invalid_args", "Use only session_read parameters.")
	}
	if req.Cursor != "" {
		if req.View != "" || req.At != "" || req.SessionID != "" || req.Limit != 0 {
			return readRequest{}, problem("invalid_args", "Send cursor alone.")
		}
		var c readCursor
		if !decodeCursor(a, Read, req.Cursor, &c) {
			return readRequest{}, problem("stale_cursor", "Repeat the original read.")
		}
		return readRequest{readCursor: c, cursor: true}, nil
	}
	return parseReadFirstPage(req)
}

func parseReadFirstPage(req Request) (readRequest, json.RawMessage) {
	r := readRequest{readCursor: readCursor{SessionID: req.SessionID, View: req.View, Limit: req.Limit}, at: req.At}
	if r.View == "" {
		r.View = readConversation
	}
	def, maxLimit := readLimits(r.View)
	if maxLimit == 0 || r.Limit < 0 || r.Limit > maxLimit {
		return r, problem("invalid_args", "Choose a supported view and limit.")
	}
	if r.Limit == 0 {
		r.Limit = def
	}
	switch r.at {
	case "", "latest", "start", "last_compaction":
		return r, nil
	}
	if r.View != readConversation {
		return r, problem("invalid_args", "Open a ref in conversation view.")
	}
	ref, ok := parseRef(r.at)
	if !ok {
		return r, problem("stale_ref", "Repeat the lookup for this ref.")
	}
	if r.SessionID != "" && r.SessionID != ref.SessionID {
		return r, problem("invalid_args", "The session ID must match the ref.")
	}
	r.ref, r.SessionID = ref, ref.SessionID
	return r, nil
}

func read(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, req Request) (json.RawMessage, error) {
	r, invalid := parseReadRequest(a, req)
	if invalid != nil {
		return invalid, nil
	}
	history := r.SessionID != ""
	boundary, ok, err := target(ctx, tx, a, caps, history, r.SessionID)
	if err != nil {
		return nil, fmt.Errorf("authorize recall read: %w", err)
	}
	if !ok || (history && r.View == readTools) {
		return problem("unavailable", "This chat or view is not available here."), nil
	}
	if r.at == "last_compaction" && boundary < 0 {
		return problem("not_compacted", "This chat has no compaction boundary."), nil
	}
	src := readSource{tx: tx, id: a.SessionID, req: r, boundary: boundary}
	if history {
		src.id = r.SessionID
	}
	// Even an index seek can traverse many rows of an excluded role while
	// looking for the next candidate. Bound wall time as well as payload work.
	work, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	w, err := src.window(work)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if work.Err() != nil {
		return (readWindow{partial: true}).page(a, r, req.MaxBytes), nil
	}
	if err != nil {
		return nil, err
	}
	if w.stale != "" {
		return problem(w.stale, "Repeat the original lookup."), nil
	}
	return w.page(a, r, req.MaxBytes), nil
}

type readWindow struct {
	entries  []readEntry
	focus    int
	offset   int
	center   bool
	backward bool
	partial  bool
	stale    string
}

func (s readSource) window(ctx context.Context) (readWindow, error) {
	w, err := s.selectWindow(ctx)
	if err == nil && s.req.View == readTools && w.stale == "" {
		err = s.resolveOutcomes(ctx, &w)
	}
	return w, err
}

func (s readSource) selectWindow(ctx context.Context) (readWindow, error) {
	switch {
	case s.req.cursor || s.req.ref.ID != 0:
		return s.aroundAnchor(ctx)
	case s.req.at == "last_compaction":
		return s.atBoundary(ctx)
	default:
		return s.atEdge(ctx, s.req.at != "start")
	}
}

func (s readSource) atEdge(ctx context.Context, backward bool) (readWindow, error) {
	es, partial, err := s.scan(ctx, nil, backward, s.req.Limit+1)
	w := readWindow{entries: es, backward: backward, partial: partial}
	if backward && len(es) > 0 {
		slices.Reverse(es)
		w.focus = len(es) - 1
		w.offset = es[w.focus].extent()
	}
	return w, err
}

func (s readSource) atBoundary(ctx context.Context) (readWindow, error) {
	key := readKey{Sequence: s.boundary}
	older, partial, err := s.scan(ctx, &key, true, s.req.Limit+1)
	if err != nil {
		return readWindow{}, err
	}
	newer, more, err := s.scan(ctx, &key, false, 1)
	slices.Reverse(older)
	w := readWindow{entries: append(older, newer...), backward: true, focus: len(older) - 1, partial: partial || more}
	if len(older) > 0 {
		w.offset = older[len(older)-1].extent()
	}
	return w, err
}

func (s readSource) aroundAnchor(ctx context.Context) (readWindow, error) {
	r := s.req
	peers, anchor, ok, err := s.anchor(ctx)
	if err != nil {
		return readWindow{}, err
	}
	if !ok {
		stale := "stale_ref"
		if r.cursor {
			stale = "stale_cursor"
		}
		return readWindow{stale: stale}, nil
	}
	limitOlder, limitNewer := r.Limit, r.Limit
	if r.cursor {
		if r.Backward {
			limitOlder, limitNewer = r.Limit+1, 1
		} else {
			limitOlder, limitNewer = 1, r.Limit+1
		}
	}
	peers = peers[max(0, anchor-limitOlder):min(len(peers), anchor+limitNewer+1)]
	anchor = min(anchor, limitOlder)
	older, partial, err := s.scan(ctx, &peers[anchor].key, true, max(0, limitOlder-anchor))
	if err != nil {
		return readWindow{}, err
	}
	newer, more, err := s.scan(ctx, &peers[anchor].key, false, max(0, limitNewer-(len(peers)-anchor-1)))
	slices.Reverse(older)
	w := readWindow{
		entries: append(append(older, peers...), newer...), focus: len(older) + anchor,
		center: !r.cursor, backward: r.Backward, offset: r.Offset, partial: partial || more,
	}
	if !r.cursor {
		w.offset = r.ref.Offset
	}
	return w, err
}
