package csp

import (
	"bytes"
	"unicode/utf8"
)

// InlineScriptHashes hashes every inline <script> body in an HTML document as
// the browser sees it. The shell and Hub-rewritten node pages are generated
// HTML, so a tag scan suffices; script data containing "<!--" escapes or a
// literal "</script" in a string is not modelled.
func InlineScriptHashes(page []byte) []string {
	var hashes []string
	// ASCII-only folding keeps offsets identical to page; Unicode case
	// mapping (İ, Kelvin sign, invalid UTF-8) can change byte lengths.
	lower := asciiLower(page)
	for offset := 0; ; {
		start := indexTag(lower, offset, "<script")
		if start < 0 {
			break
		}
		tagEnd := bytes.IndexByte(lower[start:], '>')
		if tagEnd < 0 {
			break
		}
		tagEnd += start
		end := indexTag(lower, tagEnd, "</script")
		if end < 0 {
			break
		}
		if !hasAttribute(lower[start+len("<script"):tagEnd], "src") {
			hashes = append(hashes, ScriptHash(browserScriptText(page[tagEnd+1:end])))
		}
		offset = end + len("</script")
	}
	return dedupe(hashes)
}

func asciiLower(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

// indexTag finds name (lowercase) at or after offset when followed by
// whitespace, '/', or '>', so "<scripts" or "</scriptx" do not match.
func indexTag(lower []byte, offset int, name string) int {
	for offset < len(lower) {
		i := bytes.Index(lower[offset:], []byte(name))
		if i < 0 {
			return -1
		}
		i += offset
		next := i + len(name)
		if next >= len(lower) || isHTMLSpace(lower[next]) || lower[next] == '/' || lower[next] == '>' {
			return i
		}
		offset = next
	}
	return -1
}

// hasAttribute reports whether a lowercase tag's attribute text names attr.
// Values are skipped so src inside another attribute's value never matches.
func hasAttribute(attrs []byte, attr string) bool {
	for i := 0; i < len(attrs); {
		for i < len(attrs) && (isHTMLSpace(attrs[i]) || attrs[i] == '/') {
			i++
		}
		start := i
		for i < len(attrs) && !isHTMLSpace(attrs[i]) && attrs[i] != '/' && attrs[i] != '=' && attrs[i] != '>' {
			i++
		}
		if string(attrs[start:i]) == attr {
			return true
		}
		for i < len(attrs) && isHTMLSpace(attrs[i]) {
			i++
		}
		if i < len(attrs) && attrs[i] == '=' {
			i++
			for i < len(attrs) && isHTMLSpace(attrs[i]) {
				i++
			}
			if i < len(attrs) && (attrs[i] == '"' || attrs[i] == '\'') {
				quote := attrs[i]
				i++
				for i < len(attrs) && attrs[i] != quote {
					i++
				}
				i++
			} else {
				for i < len(attrs) && !isHTMLSpace(attrs[i]) && attrs[i] != '>' {
					i++
				}
			}
		}
		if i == start {
			i++
		}
	}
	return false
}

// browserScriptText returns the UTF-8 text a browser hashes for a script
// body: WHATWG UTF-8 decoding (each maximal invalid subpart becomes U+FFFD),
// HTML input-stream newline normalization, and NUL replacement in script data.
func browserScriptText(raw []byte) []byte {
	if utf8.Valid(raw) && bytes.IndexByte(raw, '\r') < 0 && bytes.IndexByte(raw, 0) < 0 {
		return raw
	}
	out := make([]byte, 0, len(raw))
	emit := func(r rune) { out = utf8.AppendRune(out, r) }
	var cp rune
	needed, seen := 0, 0
	lowerBound, upperBound := byte(0x80), byte(0xBF)
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if needed == 0 {
			switch {
			case b == '\r':
				emit('\n')
				if i+1 < len(raw) && raw[i+1] == '\n' {
					i++
				}
			case b == 0:
				emit(utf8.RuneError)
			case b < 0x80:
				out = append(out, b)
			case b >= 0xC2 && b <= 0xDF:
				needed, cp = 1, rune(b&0x1F)
			case b >= 0xE0 && b <= 0xEF:
				if b == 0xE0 {
					lowerBound = 0xA0
				} else if b == 0xED {
					upperBound = 0x9F
				}
				needed, cp = 2, rune(b&0x0F)
			case b >= 0xF0 && b <= 0xF4:
				if b == 0xF0 {
					lowerBound = 0x90
				} else if b == 0xF4 {
					upperBound = 0x8F
				}
				needed, cp = 3, rune(b&0x07)
			default:
				emit(utf8.RuneError)
			}
			continue
		}
		if b < lowerBound || b > upperBound {
			needed, seen, cp = 0, 0, 0
			lowerBound, upperBound = 0x80, 0xBF
			emit(utf8.RuneError)
			i-- // reprocess this byte
			continue
		}
		lowerBound, upperBound = 0x80, 0xBF
		cp = cp<<6 | rune(b&0x3F)
		if seen++; seen == needed {
			emit(cp)
			needed, seen, cp = 0, 0, 0
		}
	}
	if needed != 0 {
		emit(utf8.RuneError)
	}
	return out
}
