package recall

import "encoding/json"

type searchHit struct {
	Ref      string `json:"ref"`
	Role     string `json:"role"`
	Time     string `json:"time"`
	Before   bool   `json:"before_compaction,omitempty"`
	Snippet  string `json:"snippet"`
	Redacted bool   `json:"redacted,omitempty"`
}

type searchSession struct {
	ID      string     `json:"session_id"`
	Title   string     `json:"title"`
	Updated string     `json:"updated_at"`
	BestHit *searchHit `json:"best_hit,omitempty"`
}

type searchResult struct {
	hit             searchHit
	session         searchSession
	minimum, digest string
	position        int
}

type searchPage struct {
	Scope     string           `json:"scope"`
	SessionID string           `json:"session_id,omitempty"`
	Hits      *[]searchHit     `json:"hits,omitempty"`
	Sessions  *[]searchSession `json:"sessions,omitempty"`
	Next      string           `json:"next,omitempty"`
	LimitedBy string           `json:"limited_by,omitempty"`
	Partial   bool             `json:"partial,omitempty"`
	Hint      string           `json:"hint,omitempty"`
}

func searchRender(snap *searchSnapshot, cur searchCursor, items []searchResult, partial bool, budget int) json.RawMessage {
	count := min(snap.config.limit, len(items))
	for n := count; n >= min(count, 1); n-- {
		page, next := searchMakePage(snap, cur, items, n, partial)
		if n < count && page.Next != "" {
			page.LimitedBy = "bytes"
		}
		data, _ := json.Marshal(page)
		if len(data) > budget && n == 1 {
			// A short title and snippet are preferable to losing the only hit.
			if page.Hits != nil {
				(*page.Hits)[0].Snippet = items[0].minimum
			} else {
				(*page.Sessions)[0].Title = ""
				if hit := (*page.Sessions)[0].BestHit; hit != nil {
					hit.Snippet = items[0].minimum
				}
			}
			if page.Next != "" {
				page.LimitedBy = "bytes"
			}
			data, _ = json.Marshal(page)
		}
		if len(data) <= budget {
			// Even an existing snapshot may have been evicted during the scan.
			if page.Next != "" {
				searchSnapshots.put(snap.id, snap)
			}
			next.publish()
			return data
		}
	}
	return json.RawMessage(BudgetError)
}

func searchMakePage(snap *searchSnapshot, cur searchCursor, items []searchResult, n int, partial bool) (searchPage, pendingCursor) {
	var next pendingCursor
	c := snap.config
	page := searchPage{Scope: "current", SessionID: c.id, Partial: partial}
	if c.history {
		page.Scope = "history"
	}
	if c.grouped() {
		sessions := make([]searchSession, n)
		for i := range sessions {
			sessions[i] = items[i].session
			if !c.listing() {
				hit := items[i].hit
				sessions[i].BestHit = &hit
			}
		}
		page.Sessions = &sessions
	} else {
		hits := make([]searchHit, n)
		for i := range hits {
			hits[i] = items[i].hit
		}
		page.Hits = &hits
	}
	switch {
	case partial:
		page.Hint = searchRetry
	case n == 0 && !c.history:
		page.Hint = "Try fewer words or read the prompts view."
	case n > 0 && n < len(items):
		last := items[n-1]
		cur.Snapshot, cur.Position, cur.Digest = snap.id, last.position, last.digest
		cur.Seen = append([]byte(nil), cur.Seen...)
		if len(cur.Seen) > 0 {
			for _, item := range items[:n] {
				searchSetGroup(cur.Seen, snap.candidates[item.position].group)
			}
		}
		next = encodeCursor(snap.access, Search, cur)
		page.Next, page.LimitedBy = next.token, "count"
	}
	return page, next
}
