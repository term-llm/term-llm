package recall

import (
	"encoding/json"
	"unicode/utf8"
)

type readChunk struct {
	index      int
	start, end int
	preview    string // nonempty only for an abbreviated prompt preview
}

type renderedRead struct {
	data         json.RawMessage
	older, newer pendingCursor
}

func (r *renderedRead) publish() json.RawMessage {
	r.older.publish()
	r.newer.publish()
	return r.data
}

type readPager struct {
	readWindow
	access Access
	req    readRequest
	budget int
}

func (w readWindow) page(a Access, req readRequest, budget int) json.RawMessage {
	p := readPager{readWindow: w, access: a, req: req, budget: budget}
	first, ok := w.firstChunk()
	if !ok {
		if b := p.render(nil, first.index); b != nil {
			return b.publish()
		}
		return json.RawMessage(BudgetError)
	}
	first, b := p.fit(first)
	if b == nil {
		return json.RawMessage(BudgetError)
	}
	return p.extend(first, b).publish()
}

func (w readWindow) firstChunk() (readChunk, bool) {
	i := w.focus
	if i < 0 || i >= len(w.entries) {
		return readChunk{index: min(len(w.entries), max(0, i))}, false
	}
	e := w.entries[i]
	if w.center {
		return readChunk{index: i, end: e.extent()}, true
	}
	if w.backward && w.offset > 0 {
		return readChunk{index: i, end: w.offset}, true
	}
	if !w.backward && w.offset < e.extent() {
		return readChunk{index: i, start: w.offset, end: e.extent()}, true
	}
	if w.backward {
		i--
	} else {
		i++
	}
	if i < 0 || i >= len(w.entries) {
		return readChunk{index: min(len(w.entries), max(0, i))}, false
	}
	return readChunk{index: i, end: w.entries[i].extent()}, true
}

func (p readPager) extend(first readChunk, b *renderedRead) *renderedRead {
	chunks := []readChunk{first}
	older := (p.center || p.backward) && first.start == 0
	newer := (p.center || !p.backward) && first.end == p.entries[first.index].extent()
	for len(chunks) < p.req.Limit && (older || newer) {
		if older {
			chunks, b, older = p.add(chunks, b, true)
		}
		if newer && len(chunks) < p.req.Limit {
			chunks, b, newer = p.add(chunks, b, false)
		}
	}
	return b
}

func (p readPager) add(cs []readChunk, previous *renderedRead, older bool) ([]readChunk, *renderedRead, bool) {
	i := cs[len(cs)-1].index + 1
	if older {
		i = cs[0].index - 1
	}
	if i < 0 || i >= len(p.entries) || p.entries[i].extent() > p.budget {
		return cs, previous, false
	}
	c := readChunk{index: i, end: p.entries[i].extent()}
	var candidates []readChunk
	if older {
		candidates = append([]readChunk{c}, cs...)
	} else {
		candidates = append(cs, c)
	}
	if b := p.render(candidates, 0); b != nil {
		return candidates, b, true
	}
	return cs, previous, false
}

// Fit the selected row before attempting neighbors, keeping the named passage
// (or the edge from which paging resumes) even when the full row won't fit.
func (p readPager) fit(c readChunk) (readChunk, *renderedRead) {
	if c.end-c.start <= p.budget {
		if b := p.render([]readChunk{c}, 0); b != nil {
			return c, b
		}
	}
	e := p.entries[c.index]
	if e.item.Text == "" && e.item.Preview == "" {
		return c, nil
	}
	lo, hi := p.fitRange(c)
	var best *renderedRead
	var bestChunk readChunk
	for lo <= hi {
		n := (lo + hi) / 2
		candidate := p.clipChunk(c, n)
		if b := p.render([]readChunk{candidate}, 0); b != nil {
			best, bestChunk = b, candidate
			lo = n + 1
		} else {
			hi = n - 1
		}
	}
	return bestChunk, best
}

func (p readPager) fitRange(c readChunk) (int, int) {
	i := p.entries[c.index].item
	s, offset := i.Text, c.start
	switch {
	case i.Preview != "":
		s = i.Preview
	case p.center:
		offset = p.offset
	case p.backward:
		_, n := utf8.DecodeLastRuneInString(s[c.start:c.end])
		return n, min(c.end-c.start, p.budget)
	}
	_, n := utf8.DecodeRuneInString(s[offset:])
	length := c.end - c.start
	if i.Preview != "" {
		length = len(i.Preview)
	}
	return n, min(length, p.budget)
}

func (p readPager) clipChunk(c readChunk, n int) readChunk {
	e := p.entries[c.index]
	if e.item.Preview != "" {
		c.preview = clip(e.item.Preview, n)
		return c
	}
	text := e.item.Text
	switch {
	case p.center:
		_, width := utf8.DecodeRuneInString(text[p.offset:])
		start := max(c.start, min(p.offset-(n-width)/2, c.end-n))
		c.start, c.end = readRuneCeil(text, start), start+len(clip(text[start:c.end], n))
	case p.backward:
		c.start = readRuneCeil(text, c.end-n)
	default:
		c.end = c.start + len(clip(text[c.start:c.end], n))
	}
	return c
}

func readRuneCeil(text string, offset int) int {
	for offset < len(text) && !utf8.RuneStart(text[offset]) {
		offset++
	}
	return offset
}

func (p readPager) render(chunks []readChunk, emptyPosition int) *renderedRead {
	r := readReply{Scope: "current", SessionID: p.req.SessionID, View: p.req.View, Items: make([]readItem, 0, len(chunks)), Partial: p.partial}
	if p.req.SessionID != "" {
		r.Scope = "history"
	}
	if r.Partial {
		r.Hint = "Read incomplete. Try an anchor or a narrower view."
	}
	for _, c := range chunks {
		r.Items = append(r.Items, p.item(c))
	}
	older, newer := p.continuations(chunks, emptyPosition)
	r.Older, r.Newer = older.token, newer.token
	b, err := json.Marshal(r)
	if err != nil || len(b) > p.budget {
		return nil
	}
	return &renderedRead{data: b, older: older, newer: newer}
}

func (p readPager) item(c readChunk) readItem {
	e := p.entries[c.index]
	i := e.item
	if i.Text != "" {
		i.Text = i.Text[c.start:c.end]
		i.CutBefore, i.CutAfter = c.start > 0, c.end < e.extent()
		if i.CutBefore {
			i.Ref = makeRef(p.req.SessionID, row{ID: e.key.ID}, e.item.Text, c.start)
		}
	}
	if c.preview != "" && len(c.preview) < len(i.Preview) {
		i.Preview, i.Clipped = c.preview, true
	}
	return i
}

func (p readPager) continuations(cs []readChunk, emptyPosition int) (older, newer pendingCursor) {
	if len(cs) == 0 {
		if emptyPosition > 0 {
			e := p.entries[emptyPosition-1]
			older = p.cursor(e, e.extent(), true)
		}
		if emptyPosition < len(p.entries) {
			newer = p.cursor(p.entries[emptyPosition], 0, false)
		}
		return older, newer
	}
	first, last := cs[0], cs[len(cs)-1]
	if first.start > 0 || first.index > 0 {
		older = p.cursor(p.entries[first.index], first.start, true)
	}
	if last.index+1 < len(p.entries) || last.end < p.entries[last.index].extent() {
		newer = p.cursor(p.entries[last.index], last.end, false)
	}
	return older, newer
}

func (p readPager) cursor(e readEntry, offset int, backward bool) pendingCursor {
	return encodeCursor(p.access, Read, readCursor{
		SessionID: p.req.SessionID, Key: e.key, Offset: offset, Digest: e.digest,
		View: p.req.View, Limit: p.req.Limit, Backward: backward,
	})
}
