package agyproxy

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	promptMarker     = "<term_llm_prompt"
	promptClose      = "\n</term_llm_prompt>"
	userRequestOpen  = "<USER_REQUEST>\n"
	userRequestClose = "\n</USER_REQUEST>"
)

var (
	promptHeader     = regexp.MustCompile(`\A<term_llm_prompt sha256="([0-9a-f]{64})">\n`)
	promptTruncation = regexp.MustCompile(`\n<truncated ([0-9]+) bytes>\z`)
)

func promptEnvelopeOpen(hash string) string {
	return `<term_llm_prompt sha256="` + hash + `">` + "\n"
}

func promptEnvelope(hash, prompt string) string {
	return promptEnvelopeOpen(hash) + prompt + promptClose
}

// expandStagedPrompts scans every historical user turn on every generation.
// Markers inside quoted/nested text, model output, and tool slots are not sources.
// Nothing restored here is rescanned, even if the original itself quotes markers.
func expandStagedPrompts(request map[string]any, home string) (bool, error) {
	contents, _ := request["contents"].([]any)
	changed, restoredBytes := false, 0
	for _, raw := range contents {
		content, _ := raw.(map[string]any)
		if content["role"] != "user" {
			continue
		}
		parts, _ := content["parts"].([]any)
		updated, partChanged, err := expandStagedUserParts(parts, home, &restoredBytes)
		if err != nil {
			return false, err
		}
		if partChanged {
			content["parts"] = updated
			changed = true
		}
	}
	return changed, nil
}

func expandStagedUserParts(parts []any, home string, restoredBytes *int) ([]any, bool, error) {
	changed := false
	var rebuilt []any
	for i, rawPart := range parts {
		part, _ := rawPart.(map[string]any)
		text, ok := part["text"].(string)
		if !ok {
			if rebuilt != nil {
				rebuilt = append(rebuilt, rawPart)
			}
			continue
		}
		if expandedParts, partBytes, expanded, err := expandStagedPromptParts(text, home); err != nil {
			return nil, false, fmt.Errorf("restore staged agy prompt parts: %w", err)
		} else if expanded {
			*restoredBytes += partBytes
			if *restoredBytes > maxRequestBody {
				return nil, false, errors.New("oversized restored prompt history")
			}
			if rebuilt == nil {
				rebuilt = append(make([]any, 0, len(parts)+len(expandedParts)), parts[:i]...)
			}
			rebuilt = append(rebuilt, expandedParts...)
			changed = true
			continue
		}
		restored, expanded, err := expandStagedPromptText(text, home)
		if err != nil {
			return nil, false, fmt.Errorf("restore staged agy prompt: %w", err)
		}
		if expanded {
			*restoredBytes += len(restored)
			if *restoredBytes > maxRequestBody {
				return nil, false, errors.New("oversized restored prompt history")
			}
			part["text"] = restored
			changed = true
		}
		if rebuilt != nil {
			rebuilt = append(rebuilt, rawPart)
		}
	}
	if rebuilt != nil {
		return rebuilt, changed, nil
	}
	return parts, changed, nil
}

func expandStagedPromptText(text, home string) (string, bool, error) {
	prefix, payload := "", text
	if strings.HasPrefix(payload, userRequestOpen) {
		prefix, payload = userRequestOpen, payload[len(userRequestOpen):]
	}
	if !strings.HasPrefix(payload, promptMarker) {
		return text, false, nil
	}
	match := promptHeader.FindStringSubmatch(payload)
	if match == nil {
		return "", false, errors.New("invalid staged prompt marker")
	}
	dir, err := openPromptDirectory(home, false)
	if err != nil {
		return "", false, err
	}
	defer dir.Close()
	original, err := readStagedPrompt(dir, match[1])
	if err != nil {
		return "", false, err
	}
	env := stagedEnvelope{
		openTag:  promptEnvelopeOpen(match[1]),
		closeTag: promptClose,
		body:     original,
		label:    "staged prompt",
	}
	tail, err := env.authenticate(prefix, payload)
	if err != nil {
		return "", false, err
	}
	return prefix + original + tail, true, nil
}

type stagedEnvelope struct {
	openTag, closeTag, body, label string
}

// authenticate checks payload (after an optional USER_REQUEST opening tag)
// against the staged envelope, allowing agy's exact RemoveInvisibleUnicode
// projection before any truncation cut. The truncation byte count is checked
// for positivity only (not reconciled against omitted bytes). It returns the
// validated tail shape to reattach when restoring the exact staged content.
func (e stagedEnvelope) authenticate(prefix, payload string) (string, error) {
	if tail, ok := e.matchFull(prefix, payload, e.body); ok {
		return tail, nil
	}
	cut := promptTruncation.FindStringSubmatchIndex(payload)
	if cut == nil {
		if clean := stripAgyInvisible(e.body); len(clean) < len(e.body) {
			if tail, ok := e.matchFull(prefix, payload, clean); ok {
				return tail, nil
			}
		}
		return "", fmt.Errorf("%s payload does not match staged file", e.label)
	}
	omitted, err := strconv.ParseUint(payload[cut[2]:cut[3]], 10, 64)
	if err != nil || omitted == 0 {
		return "", fmt.Errorf("invalid %s truncation count", e.label)
	}
	captured, wrapped := payload[:cut[0]], prefix != ""
	// promptPrefixMatches inspects at most len(captured) bytes plus one full
	// rune (utf8.UTFMax) after a stripped trailing U+FFFD, so bounding the
	// projected output avoids allocating multi-MiB wire copies.
	limit := len(captured) + utf8.UTFMax
	if !promptPrefixMatches(e.boundedPrefix(wrapped, limit, false), captured) &&
		!promptPrefixMatches(e.boundedPrefix(wrapped, limit, true), captured) {
		return "", fmt.Errorf("truncated %s prefix does not match staged file", e.label)
	}
	if wrapped {
		return userRequestClose, nil
	}
	return "", nil
}

func (e stagedEnvelope) matchFull(prefix, payload, body string) (string, bool) {
	rest, ok := strings.CutPrefix(payload, e.openTag)
	if !ok {
		return "", false
	}
	rest, ok = strings.CutPrefix(rest, body)
	if !ok {
		return "", false
	}
	tail, ok := strings.CutPrefix(rest, e.closeTag)
	if !ok {
		return "", false
	}
	if prefix == "" && tail == "" {
		return "", true
	}
	if prefix != "" && validPromptMetadataTail(tail) {
		return tail, true
	}
	// A cut may land just after the intact envelope but before the
	// USER_REQUEST closing tag; let truncation verification handle it.
	return "", false
}

// boundedPrefix builds the expected envelope prefix up to limit bytes (or up to
// limit+utf8.UTFMax-1 when a multi-byte rune straddles limit during stripping).
func (e stagedEnvelope) boundedPrefix(wrapped bool, limit int, strip bool) string {
	var b strings.Builder
	maxWire := len(e.openTag) + len(e.body) + len(e.closeTag) + len(userRequestClose)
	b.Grow(min(limit, maxWire) + utf8.UTFMax - 1)
	write := func(s string) {
		if rem := limit - b.Len(); rem > 0 {
			b.WriteString(s[:min(len(s), rem)])
		}
	}
	write(e.openTag)
	if strip {
		for _, r := range e.body {
			if b.Len() >= limit {
				break
			}
			if agyKeepsUserRune(r) {
				b.WriteRune(r)
			}
		}
	} else {
		write(e.body)
	}
	write(e.closeTag)
	if wrapped {
		write(userRequestClose)
	}
	return b.String()
}

func stripAgyInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		if agyKeepsUserRune(r) {
			return r
		}
		return -1
	}, s)
}

// agyKeepsUserRune matches agy 1.5.20's user-message filter
// (utils.RemoveInvisibleUnicode / serializers.removeInvisibleUnicode), which
// runs over the wrapped user message before truncation and keeps only runes
// satisfying unicode.IsGraphic || unicode.IsSpace. Note that this uses the
// host Go toolchain's Unicode tables; mismatches across Unicode versions fail
// closed rather than permitting arbitrary deletions.
func agyKeepsUserRune(r rune) bool {
	return unicode.IsGraphic(r) || unicode.IsSpace(r)
}

// validPromptMetadataTail permits only agy's known metadata blocks after the
// closing USER_REQUEST, never arbitrary appended user prose.
func validPromptMetadataTail(tail string) bool {
	if !strings.HasPrefix(tail, userRequestClose) {
		return false
	}
	tail = tail[len(userRequestClose):]
	for tail != "" {
		var tag string
		switch {
		case strings.HasPrefix(tail, "\n<ADDITIONAL_METADATA>\n"):
			tag = "ADDITIONAL_METADATA"
		case strings.HasPrefix(tail, "\n<USER_SETTINGS_CHANGE>\n"):
			tag = "USER_SETTINGS_CHANGE"
		default:
			return false
		}
		close := "\n</" + tag + ">"
		end := strings.Index(tail, close)
		if end < 0 {
			return false
		}
		tail = tail[end+len(close):]
	}
	return true
}

// JSON replaces incomplete UTF-8 at byte-prefix cuts with U+FFFD. Accept that
// lossy boundary only when all preceding bytes match and the replacement can
// represent a strict partial encoding of the next known rune. Never normalize
// interior characters or tolerate any other change to the captured prefix.
func promptPrefixMatches(expected, captured string) bool {
	if len(captured) < len(expected) && strings.HasPrefix(expected, captured) {
		return true
	}
	base := captured
	for replacements := 1; replacements <= 3; replacements++ {
		if !strings.HasSuffix(base, "\ufffd") {
			break
		}
		base = strings.TrimSuffix(base, "\ufffd")
		if !strings.HasPrefix(expected, base) || len(base) >= len(expected) {
			continue
		}
		_, size := utf8.DecodeRuneInString(expected[len(base):])
		// Encoders replace either the entire incomplete sequence once or
		// each invalid byte. Keep literal U+FFFD in the base when possible.
		if size > replacements {
			return true
		}
	}
	return false
}
