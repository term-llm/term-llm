package deviceflow

import (
	"context"
	"net/http"

	"github.com/term-llm/term-llm/internal/oauth"
)

// startCopilot runs GitHub's device flow. After approval it pins the GitHub
// user and opens a Copilot session, so an account without Copilot fails during
// sign-in rather than on the first client request.
func startCopilot(ctx context.Context, transport http.RoundTripper) (Challenge, Poll, error) {
	client := oauth.NewCopilotDeviceClient(IssuerHTTPClient(transport))
	code, err := client.RequestDeviceCode(ctx)
	if err != nil {
		return Challenge{}, nil, err
	}
	// RequestDeviceCode accepts only GitHub's fixed verification page.
	challenge := Challenge{VerificationURL: code.VerificationURI, UserCode: code.UserCode}
	return challenge, func(ctx context.Context) (Credentials, error) {
		token, err := client.PollToken(ctx, code)
		if err != nil {
			return Credentials{}, err
		}
		user, err := client.UserID(ctx, token)
		if err != nil {
			return Credentials{}, err
		}
		if err := client.CheckEntitlement(ctx, token); err != nil {
			return Credentials{}, err
		}
		session, err := client.Session(ctx, token)
		if err != nil {
			return Credentials{}, err
		}
		return Credentials{GitHubToken: token, AccountID: user, AccessToken: session.Token, ExpiresAt: session.ExpiresAt, Endpoint: session.APIURL}, nil
	}, nil
}
