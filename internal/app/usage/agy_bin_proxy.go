package usage

import (
	"errors"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

// redactAgyProxyToken keeps the scoped token (literal, URL-encoded, or
// Basic-encoded) and generic secret patterns out of agy-provided response text.
func redactAgyProxyToken(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	orig := err.Error()
	redacted := proxyclient.RedactAgyProxyText(orig, token, "")
	if redacted == orig {
		return err
	}
	return errors.New(redacted)
}
