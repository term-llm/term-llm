package memory

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/inspect"
	memorydb "github.com/term-llm/term-llm/internal/memory"
)

var (
	ErrWebMemoryRequest  = errors.New("invalid memory request")
	ErrWebMemoryMissing  = errors.New("memory fragment not found")
	ErrWebMemoryReadonly = errors.New("memory fragment is not editable")
)

const (
	webMemoryPageSize         = 25
	webMemoryMaxPage          = 100
	webMemorySources          = 20
	webMemoryPathSize         = 512
	webMemorySearchCandidates = 256
	webMemoryResponseBytes    = 64 << 10
)

// WebFragmentRequest is a single agent-scoped Web memory operation.
type WebFragmentRequest struct {
	Op      string  `json:"op"`
	Agent   string  `json:"agent"`
	Path    string  `json:"path,omitempty"`
	Prefix  string  `json:"prefix,omitempty"`
	Cursor  string  `json:"cursor,omitempty"`
	Limit   int     `json:"limit,omitempty"`
	Query   string  `json:"query,omitempty"`
	Content *string `json:"content,omitempty"`
	IfMatch string  `json:"ifMatch,omitempty"`
}

type WebFragmentList struct {
	Items      []memorydb.FragmentMetadata `json:"items"`
	NextCursor string                      `json:"nextCursor,omitempty"`
}

type WebFragmentMatch struct {
	Path    string  `json:"path"`
	Excerpt string  `json:"excerpt"`
	Score   float64 `json:"score"`
}

type WebFragmentSearch struct {
	Items []WebFragmentMatch `json:"items"`
}

type WebFragmentSource struct {
	SessionID string `json:"sessionId"`
	TurnStart int    `json:"turnStart"`
	TurnEnd   int    `json:"turnEnd"`
}

type WebFragmentRead struct {
	memorydb.FragmentMetadata
	Content          string              `json:"content"`
	Editable         bool                `json:"editable"`
	Revision         string              `json:"revision,omitempty"`
	ContentOmitted   bool                `json:"contentOmitted,omitempty"`
	Sources          []WebFragmentSource `json:"sources"`
	SourcesTruncated bool                `json:"sourcesTruncated"`
}

type WebFragmentSaved struct {
	Path     string `json:"path"`
	Revision string `json:"revision,omitempty"`
}

// Apply resolves the native store and applies configured memory protection. It
// doesn't load session state, agents, providers or embedding configuration.
func (r WebFragmentRequest) Apply(ctx context.Context, paths Paths, cfg config.MemoryConfig) (any, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	p, err := newMemoryProtection(cfg)
	if err != nil {
		return nil, err
	}
	if r.Path != "" && !p.webPathVisible(r.Path) {
		if r.Op == "read" {
			return nil, ErrWebMemoryMissing
		}
		return nil, ErrWebMemoryReadonly
	}
	dbConfig := memorydb.Config{Path: paths.resolve()}
	if r.Op == "create" || r.Op == "update" || r.Op == "delete" {
		return r.write(ctx, dbConfig, p)
	}
	store, err := memorydb.OpenReadOnlyStore(ctx, dbConfig)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	if r.Limit == 0 {
		r.Limit = webMemoryPageSize
	}
	switch r.Op {
	case "list":
		return r.list(ctx, store, p)
	case "search":
		return r.search(ctx, store, p)
	default:
		return r.read(ctx, store, p)
	}
}

func (r WebFragmentRequest) validate() error {
	if !agents.IsSafeLookupName(r.Agent) || strings.TrimSpace(r.Agent) != r.Agent || len(r.Agent) > 256 {
		return fmt.Errorf("%w: a valid agent is required", ErrWebMemoryRequest)
	}
	if r.Limit < 0 || r.Limit > webMemoryMaxPage {
		return fmt.Errorf("%w: limit must be between 1 and %d when specified", ErrWebMemoryRequest, webMemoryMaxPage)
	}
	if r.Path != "" && !validWebFragmentPath(r.Path) ||
		r.Prefix != "" && !validWebFragmentPath(strings.TrimSuffix(r.Prefix, "/")) ||
		r.Cursor != "" && (!validWebFragmentPath(r.Cursor) || !strings.HasPrefix(r.Cursor, r.Prefix)) {
		return fmt.Errorf("%w: expected a canonical fragment path", ErrWebMemoryRequest)
	}
	// Keep the operations single-purpose, including writes from untyped clients.
	switch r.Op {
	case "list":
		if r.Path == "" && r.Query == "" && r.Content == nil && r.IfMatch == "" {
			return nil
		}
	case "search":
		if r.Path == "" && r.Prefix == "" && r.Cursor == "" && r.Content == nil && r.IfMatch == "" &&
			strings.TrimSpace(r.Query) != "" && len(r.Query) <= 512 && webMemoryText(r.Query) {
			return nil
		}
	case "read", "create", "update", "delete":
		if r.Path != "" && r.Prefix == "" && r.Cursor == "" && r.Query == "" && r.Limit == 0 {
			return r.validatePathOperation()
		}
	}
	return fmt.Errorf("%w: invalid fields for memory operation", ErrWebMemoryRequest)
}

func (r WebFragmentRequest) validatePathOperation() error {
	if r.Op == "update" || r.Op == "delete" {
		if strings.TrimSpace(r.IfMatch) == "" || len(r.IfMatch) > 128 {
			return fmt.Errorf("%w: a valid ifMatch revision is required", ErrWebMemoryRequest)
		}
	} else if r.IfMatch != "" {
		return fmt.Errorf("%w: ifMatch is only accepted for update or delete", ErrWebMemoryRequest)
	}
	if r.Op == "update" || r.Op == "create" {
		if r.Content == nil || !webMemoryText(*r.Content) {
			return fmt.Errorf("%w: content must be valid Markdown text", ErrWebMemoryRequest)
		}
		if err := validateFragmentContent(*r.Content); err != nil {
			return fmt.Errorf("%w: %v", ErrWebMemoryRequest, err)
		}
	} else if r.Content != nil {
		return fmt.Errorf("%w: this operation does not accept content", ErrWebMemoryRequest)
	}
	return nil
}

func validWebFragmentPath(value string) bool {
	canonical, err := validateFragmentPath(value)
	return err == nil && canonical == value && len(value) <= webMemoryPathSize &&
		utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func webMemoryText(text string) bool {
	return utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) < 0
}

func (p *memoryProtection) webPathVisible(path string) bool {
	return validWebFragmentPath(path) && !p.excluded(path) && p.check(path) == nil
}

func (r WebFragmentRequest) list(ctx context.Context, store *memorydb.Store, p *memoryProtection) (WebFragmentList, error) {
	items, err := store.ListFragmentMetadata(ctx, r.Agent, r.Prefix, r.Cursor, r.Limit+1, p.webPathVisible)
	if err != nil {
		return WebFragmentList{}, err
	}
	result := WebFragmentList{Items: items}
	if len(items) > r.Limit {
		result.NextCursor = items[r.Limit-1].Path
		result.Items = items[:r.Limit]
	}
	for i := range result.Items {
		result.Items[i].Source = p.webSourceLabel(result.Items[i].Source)
	}
	return result, nil
}

func (p *memoryProtection) webSourceLabel(source string) string {
	if !webMemoryText(source) {
		return ""
	}
	return inspect.TruncateUTF8(p.sanitize(source), 512)
}

func (r WebFragmentRequest) search(ctx context.Context, store *memorydb.Store, p *memoryProtection) (WebFragmentSearch, error) {
	result := WebFragmentSearch{Items: make([]WebFragmentMatch, 0, r.Limit)}
	match := memoryExcerptPattern(r.Query)
	err := store.VisitFragmentMatches(ctx, r.Agent, r.Query, webMemorySearchCandidates, func(path, content string, score float64) bool {
		// Don't expose even a match/score for protected bodies. Checking a raw
		// FTS snippet instead could miss a secret split across its boundary.
		if p.webPathVisible(path) && webMemoryText(content) && p.check(content) == nil && p.webTrimmedSafe(content) {
			result.Items = append(result.Items, WebFragmentMatch{Path: path, Excerpt: memoryExcerpt(content, match), Score: score})
		}
		return len(result.Items) < r.Limit
	})
	return result, err
}

// FTS chooses and ranks results, then a literal text match gives the excerpt
// some context. Path-only/tokenizer-specific matches can fall back to the start.
func memoryExcerptPattern(query string) *regexp.Regexp {
	terms := strings.FieldsFunc(query, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	if len(terms) == 0 {
		return nil
	}
	for i, term := range terms {
		terms[i] = regexp.QuoteMeta(term)
	}
	return regexp.MustCompile("(?i:" + strings.Join(terms, "|") + ")")
}

func memoryExcerpt(content string, match *regexp.Regexp) string {
	lead := ""
	if match != nil {
		if at := match.FindStringIndex(content); at != nil && at[0] > 80 {
			start := len(inspect.TruncateUTF8(content, at[0]-80))
			content = content[start:]
			lead = "…"
		}
	}
	text := inspect.TruncateUTF8(content, 512-len(lead)-len("…"))
	if len(text) < len(content) {
		text += "…"
	}
	return lead + text
}

func (r WebFragmentRequest) read(ctx context.Context, store *memorydb.Store, p *memoryProtection) (WebFragmentRead, error) {
	f, sources, err := store.InspectFragment(ctx, r.Agent, r.Path, webMemorySources+1)
	if err != nil {
		return WebFragmentRead{}, err
	}
	if f == nil {
		return WebFragmentRead{}, ErrWebMemoryMissing
	}
	result := WebFragmentRead{FragmentMetadata: f.FragmentMetadata, Sources: []WebFragmentSource{}}
	result.Source = p.webSourceLabel(result.Source)
	if f.Content == nil || !webMemoryText(*f.Content) {
		result.ContentOmitted = true
	} else {
		// Redact the complete body; a redacted or invalid editor buffer can
		// never be used to overwrite (or delete) the stored original.
		redacted, hits := p.redactor.Redact(*f.Content)
		trimmedSafe := p.webTrimmedSafe(*f.Content)
		if len(redacted) > webMemoryResponseBytes || !trimmedSafe {
			result.ContentOmitted = true
		} else {
			result.Content = redacted
		}
		if len(hits) == 0 && !result.ContentOmitted && validateFragmentContent(*f.Content) == nil {
			result.Editable, result.Revision = true, f.Revision()
		}
	}
	result.SourcesTruncated = len(sources) > webMemorySources
	for _, source := range sources[:min(len(sources), webMemorySources)] {
		if !safeWebSourceID(source.SessionID) || p.check(source.SessionID) != nil ||
			source.TurnStart < 0 || source.TurnEnd <= source.TurnStart {
			result.SourcesTruncated = true
			continue
		}
		result.Sources = append(result.Sources, WebFragmentSource{source.SessionID, source.TurnStart, source.TurnEnd})
	}
	return result, nil
}

func safeWebSourceID(id string) bool {
	// ui.sessions.open interprets positive numeric selectors as chat numbers,
	// not exact IDs. An old or malformed source must not open a different chat.
	if number, err := strconv.ParseInt(id, 10, 64); err == nil && number > 0 {
		return false
	}
	return strings.TrimSpace(id) == id && agents.IsSafeLookupName(id)
}

// The native write guard checks the whitespace-normalized form as well as
// the full text. Don't expose an unredacted body under that same policy.
func (p *memoryProtection) webTrimmedSafe(content string) bool {
	trimmed := strings.TrimSpace(content)
	return trimmed == content || p.check(trimmed) == nil
}

func (p *memoryProtection) webFragmentEditable(f *memorydb.InspectedFragment) bool {
	return f.Content != nil && validateFragmentContent(*f.Content) == nil && webMemoryText(*f.Content) && p.fragment(f.Path, *f.Content) == nil
}

func (r WebFragmentRequest) write(ctx context.Context, cfg memorydb.Config, p *memoryProtection) (WebFragmentSaved, error) {
	if r.Content != nil && p.fragment(r.Path, *r.Content) != nil {
		return WebFragmentSaved{}, fmt.Errorf("%w: content rejected by memory protection policy", ErrWebMemoryRequest)
	}
	var revision string
	var err error
	if r.Op == "create" {
		revision, err = memorydb.CreateManualFragment(ctx, cfg, r.Agent, r.Path, *r.Content)
	} else {
		revision, err = memorydb.EditFragment(ctx, cfg, r.Agent, r.Path, r.IfMatch, r.Content, func(f *memorydb.InspectedFragment) error {
			if !p.webFragmentEditable(f) {
				return ErrWebMemoryReadonly
			}
			return nil
		})
	}
	return WebFragmentSaved{Path: r.Path, Revision: revision}, err
}
