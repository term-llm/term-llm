package extensions

import (
	"path"
	"regexp"
	"sort"
	"strings"
)

// Severity ranks a static check rule. High findings need explicit approval
// before a non-interactive install or update proceeds.
type Severity string

const (
	SeverityHigh   Severity = "high"
	SeverityMedium Severity = "medium"
	SeverityLow    Severity = "low"
)

// Rule is one pattern the static check looks for. Rules inform rather than
// block: a determined author can hide any of these, and some match harmless
// code. Their value is that text in the scanned code cannot argue them away.
type Rule struct {
	ID       string
	Label    string
	Severity Severity
	exts     []string
	pattern  *regexp.Regexp
	// skipComments ignores lines that are only comments, so bundled libraries'
	// license headers and doc links don't flag as external URLs.
	skipComments bool
}

// Finding is one rule match.
type Finding struct {
	Rule    *Rule
	File    string
	Line    int
	Excerpt string
}

var scriptExts = []string{".js", ".mjs"}

var staticRules = []*Rule{
	{ID: "sql-files", Label: "mentions opening server files or loading native code from SQL", Severity: SeverityHigh, exts: []string{".sql"},
		pattern: regexp.MustCompile(`(?i)\b(?:attach|detach)\b|\bvacuum\s+into\b|\b(?:load_extension|readfile|writefile)\s*\(`)},
	{ID: "token", Label: "reads the web UI's sign-in token", Severity: SeverityHigh, exts: scriptExts,
		pattern: regexp.MustCompile(`term_llm_token`)},
	{ID: "remote-code", Label: "loads code from another site", Severity: SeverityHigh, exts: scriptExts,
		pattern: regexp.MustCompile(`(?:import\s*\(\s*|from\s*|import\s*)['"` + "`" + `](?:(?:https?:)?//|data:|blob:)|importScripts\s*\(|\bnew\s+(?:Shared)?Worker\s*\(|createElement\s*\(\s*['"` + "`" + `](?:script|iframe)`)},
	{ID: "eval", Label: "runs code built from strings", Severity: SeverityHigh, exts: scriptExts,
		pattern: regexp.MustCompile(`\beval\b|\bFunction\s*\(|\bset(?:Timeout|Interval)\s*\(\s*['"` + "`" + `]`)},
	{ID: "session-create", Label: "can create persistent chat sessions", Severity: SeverityLow, exts: scriptExts, skipComments: true,
		pattern: regexp.MustCompile(`\bsessions\s*\??\.\s*create\s*\(`)},
	{ID: "network", Label: "sends network requests", Severity: SeverityMedium, exts: scriptExts,
		pattern: regexp.MustCompile(`\bfetch\s*\(|\bXMLHttpRequest\b|\bnew\s+WebSocket\b|\bEventSource\b|\bsendBeacon\b|\bRTCPeerConnection\b|\bnew\s+Image\s*\(`)},
	{ID: "dynamic-import", Label: "imports a module chosen at runtime", Severity: SeverityMedium, exts: scriptExts,
		pattern: regexp.MustCompile(`\bimport\s*\(\s*[^'"` + "`" + `\s)]`)},
	{ID: "navigation", Label: "navigates or opens windows", Severity: SeverityMedium, exts: scriptExts,
		pattern: regexp.MustCompile(`\bwindow\.open\s*\(|\b(?:window|document|globalThis|self|top)\.location(?:\.href)?\s*=[^=]|\blocation\.href\s*=[^=]|\blocation\.(?:assign|replace)\s*\(|\.submit\s*\(\s*\)`)},
	{ID: "storage", Label: "uses browser storage, where the web UI keeps its sign-in token", Severity: SeverityMedium, exts: scriptExts,
		pattern: regexp.MustCompile(`\blocalStorage\b|\bsessionStorage\b|\bindexedDB\b|\bdocument\.cookie\b`)},
	{ID: "encoded", Label: "decodes or hides strings", Severity: SeverityMedium, exts: scriptExts,
		pattern: regexp.MustCompile(`\batob\s*\(|String\.fromCharCode\s*\(|(?:\\x[0-9a-fA-F]{2}){8}|(?:\\u[0-9a-fA-F]{4}){8}`)},
	{ID: "blob", Label: "contains a long encoded blob", Severity: SeverityLow, exts: append([]string{".css", ".json"}, scriptExts...),
		pattern: regexp.MustCompile(`[A-Za-z0-9+/]{300,}={0,2}`)},
	{ID: "external-url", Label: "mentions another site", Severity: SeverityLow, exts: scriptExts, skipComments: true,
		pattern: regexp.MustCompile(`(?:https?:)?//[a-zA-Z0-9-]+\.[a-zA-Z0-9.-]+`)},
	{ID: "css-remote", Label: "loads styles, fonts or images from another site", Severity: SeverityMedium, exts: []string{".css", ".svg"},
		pattern: regexp.MustCompile(`(?i)(?:url\(\s*['"]?|@import\s+['"]|image-set\(\s*['"])(?:https?:)?//|url\(\s*['"]?\\`)},
	{ID: "svg-script", Label: "has script or event handlers in an SVG", Severity: SeverityHigh, exts: []string{".svg"},
		pattern: regexp.MustCompile(`(?i)<script|[\s/"']on[a-z]+\s*=|<foreignObject|javascript:`)},
	{ID: "svg-remote", Label: "links an SVG to another site", Severity: SeverityMedium, exts: []string{".svg"},
		pattern: regexp.MustCompile(`(?i)href\s*=\s*['"](?:https?:)?//`)},
}

// maxLineLength marks a line as minified. Minified code can't be read in a
// review, so it is flagged once per file.
const maxLineLength = 2000

var minifiedRule = &Rule{ID: "minified", Label: "contains minified code that is hard to review", Severity: SeverityLow}

// ignoredURL is a URL that is a namespace identifier, not a request.
var ignoredURL = regexp.MustCompile(`//www\.w3\.org/`)

// StaticCheck scans an extension's text files for the rule set. It never runs
// the code.
func StaticCheck(files map[string][]byte) []Finding {
	return StaticCheckChanges(nil, files)
}

// StaticCheckChanges reports only lines that are new relative to previous, so an
// update is checked for what it adds. A nil previous checks every line.
func StaticCheckChanges(previous, files map[string][]byte) []Finding {
	var findings []Finding
	for _, name := range sortedKeys(files) {
		old := lineSet(previous[name])
		findings = append(findings, checkFile(name, files[name], old)...)
	}
	sort.SliceStable(findings, func(i, j int) bool {
		return severityRank(findings[i].Rule.Severity) < severityRank(findings[j].Rule.Severity)
	})
	return findings
}

// HighestSeverity returns the most severe finding's level, or "".
func HighestSeverity(findings []Finding) Severity {
	best := Severity("")
	for _, f := range findings {
		if best == "" || severityRank(f.Rule.Severity) < severityRank(best) {
			best = f.Rule.Severity
		}
	}
	return best
}

func severityRank(s Severity) int {
	switch s {
	case SeverityHigh:
		return 0
	case SeverityMedium:
		return 1
	default:
		return 2
	}
}

func checkFile(name string, data []byte, old map[string]bool) []Finding {
	ext := strings.ToLower(path.Ext(name))
	var rules []*Rule
	for _, r := range staticRules {
		for _, e := range r.exts {
			if e == ext {
				rules = append(rules, r)
			}
		}
	}
	if len(rules) == 0 {
		return nil
	}
	text := string(data)
	lines := strings.Split(text, "\n")
	// starts[i] is the byte offset of line i+1, so a match anywhere in the file
	// maps back to its line. Rules run over the whole file, so a call split
	// across lines still matches.
	starts := make([]int, len(lines))
	for i, offset := 1, 0; i < len(lines); i++ {
		offset += len(lines[i-1]) + 1
		starts[i] = offset
	}
	lineOf := func(offset int) int { return sort.Search(len(starts), func(i int) bool { return starts[i] > offset }) }
	var findings []Finding
	if ext != ".svg" {
		for i, line := range lines {
			if len(line) > maxLineLength && !old[strings.TrimSuffix(line, "\r")] {
				findings = append(findings, Finding{Rule: minifiedRule, File: name, Line: i + 1, Excerpt: excerpt(line, 0)})
				break
			}
		}
	}
	for _, r := range rules {
		count, last := 0, 0
		for _, loc := range r.pattern.FindAllStringIndex(text, -1) {
			n := lineOf(loc[0])
			line := strings.TrimSuffix(lines[n-1], "\r")
			if n == last || old[line] || (r.skipComments && isCommentLine(line)) {
				continue
			}
			last = n
			if r.ID == "external-url" && ignoredURL.MatchString(text[loc[0]:loc[1]]+"/") {
				continue
			}
			// A rule that matches all over a file says nothing new after the first
			// few hits.
			if count++; count > 5 {
				break
			}
			findings = append(findings, Finding{Rule: r, File: name, Line: n, Excerpt: excerpt(line, loc[0]-starts[n-1])})
		}
	}
	return findings
}

func isCommentLine(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "*")
}

// excerpt returns up to 100 characters of line around offset.
func excerpt(line string, offset int) string {
	const width = 100
	if offset > len(line) {
		offset = len(line)
	}
	start := offset - 30
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(line) {
		end = len(line)
	}
	s := strings.TrimSpace(strings.ToValidUTF8(line[start:end], "?"))
	if start > 0 {
		s = "…" + s
	}
	if end < len(line) {
		s += "…"
	}
	return s
}

func lineSet(data []byte) map[string]bool {
	if data == nil {
		return nil
	}
	set := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		set[strings.TrimSuffix(line, "\r")] = true
	}
	return set
}
