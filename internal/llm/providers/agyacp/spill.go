package agyacp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const resultBudget = 9000
const promptBudget = 150000

// Spill IDs are content hashes scoped by the private session directory. Never
// accept paths, and never look into agy's own conversation/credential store.
func (p *Provider) spill(text string) (string, error) {
	p.mu.Lock()
	dir := p.state.SessionDir
	p.mu.Unlock()
	return spillText(dir, text)
}
func spillText(sessionDir, text string) (string, error) {
	dir := filepath.Join(sessionDir, "spills")
	if err := privateDir(dir); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(text))
	id := hex.EncodeToString(sum[:])
	if err := writePrivate(filepath.Join(dir, id), []byte(text)); err != nil {
		return "", err
	}
	return id, nil
}

func utf8Head(text string, n int) string {
	if n >= len(text) {
		return text
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

func utf8Tail(text string, n int) string {
	if n >= len(text) {
		return text
	}
	if n <= 0 {
		return ""
	}
	start := len(text) - n
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}

func (p *Provider) budgetText(text string, budget int) (string, error) {
	p.mu.Lock()
	dir := p.state.SessionDir
	p.mu.Unlock()
	return budgetText(dir, text, budget)
}
func budgetText(dir, text string, budget int) (string, error) {
	if len(text) <= budget {
		return text, nil
	}
	id, err := spillText(dir, text)
	if err != nil {
		return "", err
	}
	marker := fmt.Sprintf("\n[Full output: read_spill(id=%q, offset=0), %d bytes. Offsets are UTF-8 byte offsets.]\n", id, len(text))
	remaining := budget - len(marker)
	if remaining < 0 {
		return "", fmt.Errorf("spill marker exceeds output budget")
	}
	return utf8Head(text, remaining/2) + marker + utf8Tail(text, remaining-remaining/2), nil
}

func (p *Provider) readSpill(id string, offset int) (string, error) {
	p.mu.Lock()
	dir := p.state.SessionDir
	p.mu.Unlock()
	return readSpill(dir, id, offset, p.outputBudget.LoadAsInt())
}
func readSpill(sessionDir, id string, offset, budget int) (string, error) {
	if len(id) != 64 {
		return "", fmt.Errorf("invalid spill ID")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", fmt.Errorf("invalid spill ID")
	}
	root, err := os.OpenRoot(filepath.Join(sessionDir, "spills"))
	if err != nil {
		return "", err
	}
	defer root.Close()
	file, err := root.Open(id)
	if err != nil {
		return "", fmt.Errorf("read session spill: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if offset < 0 || int64(offset) > info.Size() {
		return "", fmt.Errorf("offset outside spill")
	}
	maxText := budget - 300
	if maxText < utf8.UTFMax {
		return "", fmt.Errorf("spill byte budget too small")
	}
	data := make([]byte, maxText+utf8.UTFMax)
	n, err := file.ReadAt(data, int64(offset))
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("read session spill: %w", err)
	}
	data = data[:n]
	var text strings.Builder
	consumed := 0
	for consumed < len(data) {
		r, size := utf8.DecodeRune(data[consumed:])
		width := utf8.RuneLen(r)
		if text.Len()+width > maxText {
			break
		}
		text.WriteRune(r)
		consumed += size // invalid bytes consume one byte, never stall
	}
	next := offset + consumed
	return text.String() + "\n[read_spill " + id + " next offset=" + strconv.Itoa(next) + " total=" + strconv.FormatInt(info.Size(), 10) + " eof=" + strconv.FormatBool(int64(next) == info.Size()) + "]", nil
}

func (p *Provider) budgetPrompt(text string) (string, error) {
	if len(text) <= promptBudget {
		return text, nil
	}
	if p.ephemeral || p.noTools {
		return "", fmt.Errorf("agy-bin safe-mode ephemeral prompt exceeds %d bytes; this tool-free process cannot read prompt spills", promptBudget)
	}
	id, err := p.spill(text)
	if err != nil {
		return "", err
	}
	marker := fmt.Sprintf("\n[Full prompt/attachment content (%d bytes): read_spill(id=%q, offset=0). Read it before answering.]\n", len(text), id)
	remaining := promptBudget - len(marker)
	if remaining <= 0 {
		return marker, nil
	}
	headLen := remaining / 2
	tailLen := remaining - headLen
	return utf8Head(text, headLen) + marker + utf8Tail(text, tailLen), nil
}
