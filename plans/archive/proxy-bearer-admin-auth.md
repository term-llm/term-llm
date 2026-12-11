# Proxy admin bearer header auth, aligned with serve
Status: implemented

Shipped as planned, with these deviations. The pure credential logic lives in a
new `internal/app/proxy/adminauth` package: header parsing, CSRF derivation, the
mutation and non-browser policy, the invalid-secret `Throttle`, and secret, origin
and host-grant helpers. This keeps `internal/app/proxy` under the 15,000-line
package ratchet. `login`, host secrets and bearer auth now share one `Throttle`
instead of two copies of the map logic. The proxy already required a matching
`Origin` on every admin mutation. A non-browser bearer request, with neither
`Origin` nor `Sec-Fetch-Site`, defers that check until the header is
authenticated. Passkey ceremonies and the login form still always require
`Origin`.

Review follow-ups:
- `Authorization` schemes other than `Bearer` (for example, `Basic` forwarded by
  a gateway) are ignored rather than rejected.
- `auth/status` counts an invalid header toward the throttle but still returns
  200 with `bearer: false`, so sign-in stays available.
- The admin secret must not carry the admin API key prefix.
- Bootstrap and recovery files, including disabled but readable ones, must
  differ from the admin secret.
- The UI uses the header after a cookie sign-out and offers Retry when that
  fails.

## Goal

Let a third party (an SSO gateway in front of the browser UI, or a service that
calls the admin API) authenticate to `term-llm serve proxy` administration with
a header, without a passkey or an interactive login form.

## Alignment: no new pattern

`serve` web and Hub already share one header-auth pattern: an operator-provisioned
shared secret, sent as `Authorization: Bearer <secret>` (web also accepts
`X-Api-Key`), compared over hashes in constant time. Hub also accepts that
secret alongside passkey sessions (`--auth passkey --token ...`,
`browserauth.Handler.AuthenticateRequest`).

The proxy already has the secret (`--admin-token-file`, `--auth token`) but only
accepts it in the login form's JSON body. The change makes that same secret a
real bearer credential. There is no `--auth header` mode, no configurable header
name, no identity header, and no IP allowlist.

| | serve web / Hub | proxy today | proxy after |
|---|---|---|---|
| Modes | `bearer`, `passkey`, `none` | `passkey`, `token` | `passkey`, `bearer` (`token` alias) |
| Secret source | `--token` / env | `--admin-token-file` | unchanged |
| Header | `Authorization: Bearer`, `X-Api-Key` (web) | none (login form only) | `Authorization: Bearer`, `X-Api-Key` |
| Secret alongside passkey | Hub: yes | rejected | yes, opt-in with `--admin-token-file` |

Admin API keys (`sk-tlpadm-…`, `/_proxy/manage/v1/`) stay as they are: revocable,
scoped to client provisioning, and never valid for `/_proxy/api/*`. The bearer
admin secret gets full admin access and is not valid on `/_proxy/manage/`. This
keeps one scoped key family and one full-admin secret.

## Behaviour

- `--auth bearer --admin-token-file F`: a request to `/_proxy/api/*` that carries
  exactly one `Authorization: Bearer <secret>` or `X-Api-Key: <secret>` matching
  `F` is authenticated. Without the header, the existing login form and cookie
  session still work. `--auth token` remains an accepted alias. Internal and wire
  values normalise to `bearer`.
- `--auth passkey --admin-token-file F` (Hub parity): passkey sessions work as
  today, and the header is also accepted. The first-passkey bootstrap rules are
  unchanged. Bearer-authenticated requests cannot use `auth/*` passkey
  management (credentials, session revocation, recovery). Those routes still
  require a passkey session and recent authentication. Remove the current
  "no token bypass in passkey mode" startup error.
- Gateway use: the gateway injects the header into every request to the proxy's
  origin. `GET /_proxy/api/state` succeeds, so the existing frontend startup
  (`authStatus` → `refresh`) skips sign-in without a new flow.
- CSRF: a gateway-injected header is an ambient credential, just like a cookie. A
  bearer-authenticated non-GET request must therefore either:
  1. send `X-CSRF-Token` equal to a derived value, `sessionCSRF(adminHash)`,
     which `state`/`auth/status` return; or
  2. carry no `Origin` and no `Sec-Fetch-Site` header, which means it is a
     non-browser client. This matches Hub's `BrowserRequestAllowed`.

  The browser UI uses route 1. A machine caller uses route 2 without an extra
  round trip. A cross-site page submitting through the gateway always sends
  `Origin`, so it is rejected.
- Invalid header attempts count against the existing per-peer `attempts` bucket
  (eight per minute), using the same rules as `login`. A valid secret is never
  throttled.
- Logout under bearer auth returns 200 and does nothing. The gateway owns sign-out.
  `auth/status` reports `"bearer": true`. The UI hides **Sign out** and
  **Passkeys** for such sessions.
- Transport: document loopback or HTTPS only, the same as the manage API.
  Startup stays as it is: listener-host and `--public-url` rules do not change.

## Implementation

1. **Options** (`internal/app/proxy/passkey.go` `prepareAuthOptions`,
   `onboarding.go` `startupOptions`, `cmd/serve_proxy.go`): accept `bearer`,
   normalise `token` to `bearer`, and allow `--admin-token-file` with `passkey`.
   Update the flag help text. `Service` keeps `adminHash` in both modes.
2. **Credential extraction** (new `internal/app/proxy/admin_bearer.go`): add
   `adminBearer(r) (present, valid bool)`. It accepts exactly one
   `Authorization` value with the `Bearer` scheme, or exactly one `X-Api-Key`
   value, but not both. Do not import `internal/app/serve/hub`; the proxy has no
   serve dependency. Mirror its semantics in about 20 lines. Explicitly reject
   values with the `sk-tlpadm-` prefix.
3. **Session resolution** (`admin.go` `getSession`, `admin` dispatch): try the
   cookie or passkey session first, then the bearer. A bearer session is
   `session{csrf: sessionCSRF(adminHash), principal: {CredentialRecordID: "bearer"}, bearer: true}`.
   For the CSRF check in `admin`, apply rule (2) when `sess.bearer` is set. Keep
   `passkeyAPI` limited to passkey sessions. Make `logout` a no-op for bearer.
4. **Device setup ownership** (`device_setup.go`): a bearer owner is keyed by
   `adminHash`, and `lockDeviceSetupOwner` treats it as valid while that hash
   remains configured. A bearer setup cannot be checked or cancelled by a cookie
   session, and a cookie setup cannot be checked or cancelled by a bearer.
5. **Status/UI** (`passkey_admin.go` `authStatus`,
   `frontend/src/api/proxy-client.ts`, `frontend/proxy/app.ts`): add `bearer`
   to the auth union. Replace the `'token'` literal and update fixtures.
   `ProxyAuthStatus.bearer` hides **Sign out** and **Passkeys**.
6. **Docs** (`docs-site/content/guides/credential-proxy.md`): add a "Behind an
   auth gateway / automation" section with nginx/Caddy header-injection
   examples. Include the CSRF rule for machine callers, the difference from
   admin API keys, and how to rotate a token by replacing the file and
   restarting the proxy. Run `make docs` for flag tables.

## Tests

- `prepareAuthOptions` table: `token`→`bearer` alias; bearer without a file
  fails; passkey plus a file is accepted; passkey enrolment and recovery files
  with bearer still fail.
- Handler tests in both modes: a valid header gives a 200 `state` response; an
  invalid or missing header gives a 401; a duplicated header, both headers
  together, or a `sk-tlpadm-` admin key gives a 401; a bearer token on
  `/_proxy/manage/` gives a 401. Mutations follow the CSRF rule:
  - `Origin` without a CSRF token gives a 403;
  - `Origin` with the derived CSRF token gives a 200;
  - no `Origin` and no `Sec-Fetch-Site` gives a 200;
  - `Sec-Fetch-Site: cross-site` gives a 403.
- Throttle tests: the ninth bad header from a peer gets a 429, and a valid
  header is still accepted.
- Passkey mode plus bearer: `auth/credentials` and `auth/sessions/revoke` reject
  bearer requests.
- Device setup: bearer and cookie owners cannot see each other's attempts.
- Frontend: a test with bearer `auth/status` loads the app without sign-in, and
  **Sign out** and **Passkeys** are absent.
- Run `make check-changed`, `make complexity`, and `make plans-lint`.

## Out of scope

Custom header names, per-user identity or attribution headers, signed gateway
JWTs (Cloudflare Access, IAP), and peer CIDR trust. Add them later only if a
gateway cannot inject `Authorization` or `X-Api-Key`.
