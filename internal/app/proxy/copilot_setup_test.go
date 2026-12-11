package proxy

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/deviceflow"
	"github.com/term-llm/term-llm/internal/oauth"
)

func copilotSetupCredentials(accountID, endpoint string) deviceflow.Credentials {
	return deviceflow.Credentials{GitHubToken: "fixture-private-github", AccountID: accountID, AccessToken: "fixture-access-token", ExpiresAt: time.Now().Add(30 * time.Minute).Unix(), Endpoint: endpoint}
}

func TestCopilotSetupProvisionsAccountRouteAndReconnects(t *testing.T) {
	s := testService(t)
	admin, csrf := loginAdmin(t, s)
	const path = "copilot/setup"
	type outcome struct {
		creds deviceflow.Credentials
		err   error
	}
	approval := make(chan outcome, 1)
	s.deviceSetup.start = func(_ context.Context, kind string, _ http.RoundTripper) (deviceflow.Challenge, deviceflow.Poll, error) {
		if kind != "copilot" {
			t.Fatalf("unexpected issuer %q", kind)
		}
		return deviceflow.Challenge{VerificationURL: oauth.CopilotDeviceVerificationURL, UserCode: "ABCD-1234"}, func(ctx context.Context) (deviceflow.Credentials, error) {
			select {
			case o := <-approval:
				return o.creds, o.err
			case <-ctx.Done():
				return deviceflow.Credentials{}, ctx.Err()
			}
		}, nil
	}
	run := func(in deviceSetupInput, o outcome) deviceSetupStatus {
		t.Helper()
		challenge := readChatGPTSetupReply[deviceSetupChallenge](t, adminRequest(s, "POST", path, in, admin, csrf), 201)
		if challenge.VerificationURL != oauth.CopilotDeviceVerificationURL || challenge.UserCode != "ABCD-1234" {
			t.Fatalf("challenge %+v", challenge)
		}
		approval <- o
		s.deviceSetup.workers.Wait()
		return readChatGPTSetupReply[deviceSetupStatus](t, adminRequest(s, "GET", path+"?id="+challenge.ID, nil, admin, ""), 200)
	}

	// An account without a Copilot seat explains itself and creates nothing.
	got := run(deviceSetupInput{}, outcome{err: oauth.ErrCopilotNotEntitled})
	if got.Status != "failed" || got.Error != deviceflow.Failure("copilot", oauth.ErrCopilotNotEntitled) {
		t.Fatalf("not entitled: %+v", got)
	}
	// A session endpoint outside GitHub's Copilot hosts is never trusted.
	if got = run(deviceSetupInput{}, outcome{creds: copilotSetupCredentials("1001", "https://attacker.invalid")}); got.Status != "failed" {
		t.Fatalf("untrusted endpoint: %+v", got)
	}
	if _, err := s.store.account("copilot"); !errors.Is(err, sql.ErrNoRows) || len(s.snap.routes) != 0 {
		t.Fatal("failed sign-in left state behind")
	}

	// Copilot Free and Pro accounts get a route on the individual API host.
	creds := copilotSetupCredentials("1001", "https://api.individual.githubcopilot.com")
	if got = run(deviceSetupInput{}, outcome{creds: creds}); got != (deviceSetupStatus{Status: "connected", Route: "copilot"}) {
		t.Fatalf("connect: %+v", got)
	}
	if len(s.snap.routes) != 1 || s.snap.routes[0].Profile != "copilot" || s.snap.routes[0].Account != "copilot" || s.snap.routes[0].origin != "https://api.individual.githubcopilot.com:443" {
		t.Fatalf("route %+v", s.snap.routes)
	}
	a, err := s.store.account("copilot")
	if err != nil || a.State != "ready" || a.credentials.GitHubToken != "fixture-private-github" || a.credentials.AccessToken != "fixture-access-token" || a.endpoint != "https://api.individual.githubcopilot.com:443" || a.DeviceReconnect != deviceflow.Eligible {
		t.Fatalf("account %+v %v", a.AccountInfo, err)
	}

	// Reconnect is pinned to the original GitHub user.
	reconnect := deviceSetupInput{Account: "copilot"}
	if got = run(reconnect, outcome{creds: copilotSetupCredentials("2002", creds.Endpoint)}); got.Status != "failed" || got.Error != "Sign in to the original GitHub account, or create a separate route" {
		t.Fatalf("different GitHub user: %+v", got)
	}
	if w := adminRequest(s, "DELETE", "accounts", accountInput{Name: "copilot"}, admin, csrf); w.Code != 200 {
		t.Fatalf("signout: %d", w.Code)
	}
	if got = run(reconnect, outcome{creds: creds}); got.Status != "connected" {
		t.Fatalf("reconnect after sign-out: %+v", got)
	}
	if a, err = s.store.account("copilot"); err != nil || a.State != "ready" || a.Generation < 3 {
		t.Fatalf("reconnected account %+v %v", a.AccountInfo, err)
	}
}
