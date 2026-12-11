package mentionsearch

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	providers "github.com/term-llm/term-llm/internal/app/providers"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mentions"
)

const (
	serveMentionSearchLimit     = 10
	serveMentionMaxTextBytes    = 256 << 10
	serveMentionCacheTTL        = 10 * time.Second
	serveMentionCacheErrorTTL   = time.Second
	serveMentionCacheMaxEntries = 32
	serveMentionBuildTimeout    = 30 * time.Second
)

// Search owns bounded project indexes and asynchronous model catalog loads.
// Its zero value is ready for use; it must not be copied after first use.
type Search struct {
	mentionsCacheMu sync.Mutex
	mentionsByRoot  map[string]*cacheEntry
	// Build optionally overrides index construction before serving requests.
	Build         func(context.Context, string, mentions.BuildOptions) (*mentions.Snapshot, error)
	mentionModels mentions.ModelCatalogCache
}

// Host supplies trusted workspace resolution and shared provider discovery.
type Host interface {
	MentionConfig() *config.Config
	MentionProviders() []providers.Info
	MentionSearchRoot(context.Context, string, string, string, bool, bool) (string, error)
	ResolveMentionCatalog(provider string, live bool, now time.Time) ModelCatalog
}

type cacheEntry struct {
	snapshot *mentions.Snapshot
	builtAt  time.Time
	lastUsed time.Time
	building chan struct{}
	err      error
	errorAt  time.Time
}

type Request struct {
	Text        string `json:"text"`
	CursorUTF16 int    `json:"cursor_utf16"`
	Limit       int    `json:"limit,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	NoProject   bool   `json:"no_project,omitempty"`
	WorktreeDir string `json:"worktree_dir,omitempty"`
}

type Token struct {
	StartUTF16 int    `json:"start_utf16"`
	EndUTF16   int    `json:"end_utf16"`
	Query      string `json:"query"`
	Quoted     bool   `json:"quoted"`
}

type Segment struct {
	Text    string `json:"text"`
	Matched bool   `json:"matched"`
}

type Item struct {
	Path       string    `json:"path"`
	Kind       string    `json:"kind"`
	InsertText string    `json:"insert_text"`
	Segments   []Segment `json:"segments"`
}

type ModelItem struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Badge       string `json:"badge"`
	InsertText  string `json:"insert_text"`
	Continues   bool   `json:"continues"`
}

type Response struct {
	Active         bool        `json:"active"`
	Token          *Token      `json:"token,omitempty"`
	Items          []Item      `json:"items"`
	IndexTruncated bool        `json:"index_truncated,omitempty"`
	ModelToken     *Token      `json:"model_token,omitempty"`
	ModelItems     []ModelItem `json:"model_items,omitempty"`
	ModelOnly      bool        `json:"model_only,omitempty"`
	ModelsPending  bool        `json:"models_pending,omitempty"`
}

func (s *Search) Handle(host Host, sessionID string, firstParty bool, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if !mentions.EnabledFromEnv() {
		wire.WriteJSON(w, http.StatusOK, Response{Items: []Item{}})
		return
	}
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	var req Request
	if err := wire.DecodeJSONBody(r, &req); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if len(req.Text) > serveMentionMaxTextBytes {
		wire.WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "composer text is too large")
		return
	}
	cursor, err := wire.UTF16OffsetToByteOffset(req.Text, req.CursorUTF16)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	response := Response{Items: []Item{}}
	token, ok := mentions.ActiveTokenAt(req.Text, cursor)
	if ok {
		s.populateModelMentions(host, &response, req.Text, cursor, token)
		if !response.ModelOnly {
			status, message := s.populateFileMentions(host, sessionID, firstParty, &response, r, req, token)
			// A project or index error must not hide usable model rows, or
			// prevent a loose model lookup from revalidating pending catalogs.
			if status != http.StatusOK && len(response.ModelItems) == 0 && !response.ModelsPending {
				kind := "invalid_request_error"
				if status == http.StatusInternalServerError {
					kind = "server_error"
				}
				wire.WriteOpenAIError(w, status, kind, message)
				return
			}
		}
	}
	wire.WriteJSON(w, http.StatusOK, response)
}

func (s *Search) populateFileMentions(host Host, sessionID string, firstParty bool, response *Response, r *http.Request, req Request, token mentions.ActiveToken) (int, string) {
	root, err := host.MentionSearchRoot(r.Context(), sessionID, req.ProjectID, req.WorktreeDir, req.NoProject, firstParty)
	if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	snapshot, err := s.Snapshot(r.Context(), root)
	if err != nil {
		log.Printf("[serve] build project mention index for %s: %v", root, err)
		return http.StatusInternalServerError, "failed to build project mention index"
	}
	limit := req.Limit
	if limit <= 0 || limit > serveMentionSearchLimit {
		limit = serveMentionSearchLimit
	}
	matches := snapshot.Search(r.Context(), token.Query, limit)
	response.Items = mentionFileItems(snapshot, matches)
	response.Active = true
	response.Token = mentionWireToken(req.Text, token)
	response.IndexTruncated = snapshot.Truncated
	return http.StatusOK, ""
}

func mentionFileItems(snapshot *mentions.Snapshot, matches []mentions.Match) []Item {
	items := make([]Item, 0, len(matches))
	for _, match := range matches {
		if match.Candidate < 0 || match.Candidate >= len(snapshot.Candidates) {
			continue
		}
		candidate := snapshot.Candidates[match.Candidate]
		kind := "file"
		if candidate.Kind == mentions.KindDirectory {
			kind = "directory"
		}
		items = append(items, Item{
			Path:       candidate.Path,
			Kind:       kind,
			InsertText: mentions.InsertText(candidate.Path, candidate.Kind == mentions.KindDirectory),
			Segments:   mentionMatchSegments(candidate.Path, match.Positions),
		})
	}
	return items
}

func mentionWireToken(text string, token mentions.ActiveToken) *Token {
	start, _ := wire.ByteOffsetToUTF16Offset(text, token.Start)
	end, _ := wire.ByteOffsetToUTF16Offset(text, token.End)
	return &Token{StartUTF16: start, EndUTF16: end, Query: token.Query, Quoted: token.Quoted}
}

func mentionMatchSegments(path string, positions []int) []Segment {
	hits := make(map[int]bool, len(positions))
	for _, position := range positions {
		hits[position] = true
	}
	segments := make([]Segment, 0, len(positions)*2+1)
	var run strings.Builder
	matched := false
	first := true
	flush := func() {
		if run.Len() == 0 {
			return
		}
		segments = append(segments, Segment{Text: run.String(), Matched: matched})
		run.Reset()
	}
	for offset, r := range path {
		hit := false
		for i := 0; i < utf8.RuneLen(r); i++ {
			if hits[offset+i] {
				hit = true
				break
			}
		}
		if !first && hit != matched {
			flush()
		}
		first = false
		matched = hit
		run.WriteRune(r)
	}
	flush()
	return segments
}

func (s *Search) Snapshot(ctx context.Context, root string) (*mentions.Snapshot, error) {
	for {
		now := time.Now()
		s.mentionsCacheMu.Lock()
		if s.mentionsByRoot == nil {
			s.mentionsByRoot = make(map[string]*cacheEntry)
		}
		entry := s.mentionsByRoot[root]
		if entry == nil {
			if !s.evictMentionCacheLocked() {
				s.mentionsCacheMu.Unlock()
				return nil, errors.New("project mention index cache is busy")
			}
			entry = &cacheEntry{lastUsed: now}
			s.mentionsByRoot[root] = entry
		}
		entry.lastUsed = now
		if entry.snapshot != nil {
			snapshot := entry.snapshot
			if now.Sub(entry.builtAt) >= serveMentionCacheTTL && entry.building == nil {
				s.startMentionBuildLocked(root, entry)
			}
			s.mentionsCacheMu.Unlock()
			return snapshot, nil
		}
		if entry.err != nil && now.Sub(entry.errorAt) < serveMentionCacheErrorTTL {
			err := entry.err
			s.mentionsCacheMu.Unlock()
			return nil, err
		}
		if entry.building == nil {
			s.startMentionBuildLocked(root, entry)
		}
		building := entry.building
		s.mentionsCacheMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-building:
		}
	}
}

func (s *Search) startMentionBuildLocked(root string, entry *cacheEntry) {
	building := make(chan struct{})
	entry.building = building
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), serveMentionBuildTimeout)
		defer cancel()
		build := s.Build
		if build == nil {
			build = mentions.Build
		}
		snapshot, err := build(ctx, root, mentions.DefaultBuildOptions())
		s.mentionsCacheMu.Lock()
		defer s.mentionsCacheMu.Unlock()
		current := s.mentionsByRoot[root]
		if current != entry || entry.building != building {
			close(building)
			return
		}
		entry.building = nil
		entry.err = err
		if err != nil {
			entry.errorAt = time.Now()
			if entry.snapshot != nil {
				// A stale snapshot remains usable; delay the next refresh attempt so
				// transient Git failures do not spawn a subprocess on every keystroke.
				entry.builtAt = entry.errorAt
			}
		} else {
			entry.snapshot = snapshot
			entry.builtAt = time.Now()
		}
		close(building)
	}()
}

func (s *Search) evictMentionCacheLocked() bool {
	if len(s.mentionsByRoot) < serveMentionCacheMaxEntries {
		return true
	}
	oldestRoot := ""
	var oldest time.Time
	for root, entry := range s.mentionsByRoot {
		if entry.building != nil {
			continue
		}
		if oldestRoot == "" || entry.lastUsed.Before(oldest) {
			oldestRoot, oldest = root, entry.lastUsed
		}
	}
	if oldestRoot == "" {
		return false
	}
	delete(s.mentionsByRoot, oldestRoot)
	return true
}

// Reset drops file indexes at server startup without changing in-flight build ownership.
func (s *Search) Reset() {
	s.mentionsCacheMu.Lock()
	s.mentionsByRoot = nil
	s.mentionsCacheMu.Unlock()
}

// CloseAndDrain preserves model-provider cleanup after pending catalog loads finish.
func (s *Search) CloseAndDrain(ctx context.Context, cleanup func()) error {
	return s.mentionModels.CloseAndDrain(ctx, cleanup)
}
