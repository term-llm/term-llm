package agyacp

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Only entire short provider notices are recognized, never quoted explanations,
// markdown prose or an answer produced after a tool call. Do not substring-match
// quota/terms words: ordinary user questions routinely require those words.
var quotaNotice = regexp.MustCompile(`(?i)^(?:error: )?(?:quota exceeded|quota has been exhausted|you have (?:exhausted your quota|reached (?:the |your )quota limit) for this model|resource_exhausted: capacity unavailable|you have exhausted your capacity on this model)\.?$`)
var disabledNotice = regexp.MustCompile(`(?i)^(?:error: )?this service has been disabled (?:in this account )?for violation of the terms of service\.?$`)

func agentTextError(text string, hadTools ...bool) error {
	if len(hadTools) > 0 && hadTools[0] {
		return nil
	}
	notice := strings.TrimSpace(text)
	if len(notice) > 512 || strings.ContainsAny(notice, "\n\r") {
		return nil
	}
	if quotaNotice.MatchString(notice) {
		return &core.RateLimitError{Message: "Antigravity reported a quota/rate limit: " + notice}
	}
	if disabledNotice.MatchString(notice) {
		return fmt.Errorf("Antigravity access disabled: %s", notice)
	}
	return nil
}
