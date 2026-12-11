# Credential proxy: relay any HTTPS API

Status: implemented

All 13 decisions, the admin UI, and the guide were verified against the code.
`forwardhttp` uses `copybuf.Spool` to check late request trailers before
forwarding; relay responses also suppress upstream informational headers.
Decision 10 changed after user feedback: history now records the redacted
actual path, plus the matched rule and applied per-client header values as
separate metadata; older rows retain only their rule. History and preview
prefer an exact allow match, then the longest matching prefix. Malformed
queries are rejected, and rate-limit edits preserve approvals;
dry run checks policy without consulting the rate-limit bucket. Rules and dry
run live under **Connection**, YAML import/export under **Admin**, and adding or
rotating keys for existing relays under **Secrets**. The connection editor
preserves additional secret-backed headers from imported YAML.

## Goal

Let `term-llm serve proxy` front any ordinary HTTPS API (GitHub, Linear, a
Discourse forum, an internal service) without vendor-specific presets. A
**relay** is a provider in a new `relay` family that owns exactly one route to
one fixed HTTPS origin. Clients call `https://proxy/<prefix>/...` with their
own revocable proxy token in the API's normal key header; the proxy swaps it
for the stored key, sets operator-managed headers, enforces the allow list and
forwards. Clients never choose the destination.

User-facing pitch: "Hold a key for any service. Clients get their own
revocable token; the proxy swaps it for your key on the way to one fixed host,
for the requests you allow." Never call it an "open proxy".

Motivating example (docs recipe only, no Discourse code): Discourse uses
`Api-Key` (secret swap) and `Api-Username` (acting user: fixed, or per client).

Mockups: `tmp/proxy-relay-mockup.html` (not committed).

## Existing machinery this builds on

- Route forwarding: `internal/app/proxy/server.go` `forward` (~286) and
  `dispatch` (~503). `stripRouteHeaders` (`route_rules.go`) removes the caller
  auth header, `Authorization`, forbidden headers (incl. `Cookie`) and every
  `set_headers` name before injecting `ar.headers`. `Set-Cookie` is stripped from
  responses. Before this work, `redirects: refuse` turned every 3xx into 502.
- Headers: `HeaderRule` (`config.go`) supports `secret` (+`prefix`) and literal
  `value`. `compileHeaders` validates them.
- Policy: `validatePolicy` / `pathpolicy` allow entries (`METHOD /prefix`,
  `METHOD =/exact`, `METHOD /prefix/*`). Empty allow = everything (non-relay).
- Grants: `grants(caller, route, authority)`; authority is the
  `grantscope.Scope` fingerprint (`routeScope`, `config.go`). Any authority
  change forces re-approval. Provider approval expands to per-route grants.
- Families: `providerFamily` / `validateProvider` (`provider_structure.go`);
  unprofiled providers default to `inference`.
- Discovery: `clientProviders` (`provider_config.go`) serves granted providers
  to term-llm clients. Older clients reject unknown families
  (`internal/config/proxy_discovery.go` `validateDiscoveredProvider`).

## Decisions

1. **Family `relay`.** Explicit `family: relay` on an unprofiled provider. A
   relay provider owns exactly one route; the route has no `profile`, no
   subpath `rules`, no `account`, `websocket: false`, `usage` off,
   `billing` omitted/`unspecified`, and the provider has no `client` config
   (so provider `client.headers` can never merge into relay headers).
2. **One HTTPS origin, enforced in validation** (not just the UI): `https://`
   upstream only; no `srv://`; `allow_insecure_http` rejected.
3. **Deny by default.** A relay route must have at least one allow entry,
   including on YAML import and operator file config. `TRACE` (and `CONNECT`,
   already rejected) may not appear in relay allow entries. `GET /*` remains
   possible as an explicit choice.
4. **Redirects always refused on relays** (`redirects` must be omitted or
   `refuse`; compile as `refuse`). Separately, fix the general bug that turns
   `304 Not Modified` into 502: only 301, 302, 303, 307, 308 are refused.
   Redirect rewriting is out of scope.
5. **Browser isolation without a second origin.** Relay responses get
   `Content-Security-Policy: sandbox`, `X-Content-Type-Options: nosniff` and
   `Cache-Control: no-store` (overriding upstream values). The sandbox makes any
   rendered upstream HTML/SVG an opaque origin, so it cannot make same-origin
   requests to the admin UI on the same host. No separate listener.
6. **Per-client header values** (`client_values: [Api-Username]` on the relay
   route, max 8 names). Values are stored **in the grant row** at approval
   time (new `grants.client_values` JSON column, schema migration) and injected
   from the row returned by authorization, so the value is read atomically with
   the authorization decision and per-request maps are never shared/mutated
   (build a fresh outgoing header set; never mutate `ar.headers`). Editing a
   value means re-approving that client with the new value; there is no
   default and no inheritance. A grant missing any declared value does not
   authorize (treated as needing approval). The slot names are part of the
   route's grant scope, so adding/removing a slot forces re-approval.
   Value rules: valid header value, ≤ 1 KiB, no `$(`/`${`.
   Slot names: valid, not forbidden, not a credential header
   (`authorization`, `x-api-key`, `api-key`, `x-goog-api-key`), not equal
   (case-insensitively) to the caller auth header or any `set_headers` name.
7. **Managed headers are stripped by name regardless of value.** Every
   `set_headers` name and every `client_values` name is removed from the client
   request (all case variants, and from trailers) even when the slot is unset;
   a request carrying more than one value for any managed header is rejected
   400 (existing duplicate check extended to slots).
8. **Relay grant scope** additionally covers caller auth header/prefix,
   redirect policy and `client_values` names. Add these as `omitempty` fields
   to `grantscope.Scope` that are populated only for relay routes, so existing
   non-relay fingerprints stay byte-identical (add a regression test pinning a
   legacy fingerprint).
9. **Query-string credentials.** Relays reject (400) requests whose query has a
   parameter named like a managed header (lowercased, `-`→`_`) or one of
   `api_key`, `access_token`.
10. **Request history for relays records the actual redacted path.** Keep the
    matched allow entry or `(denied)` separately, record only applied per-client
    values (redacting recognized secrets), and display HTTP/transfer details
    instead of inference metrics. The original rule-only history did not provide
    enough context to identify API calls. Non-relay routes are unchanged.
11. **Per-client rate limit**: optional `rate_limit_per_minute` (1–100000) on
    relay routes. In-memory, keyed by caller ID + route, fixed 60 s token
    bucket. Over-limit requests get 429 with `Retry-After`, are not
    dispatched, and are recorded with outcome `rate_limited`. Not part of the
    grant scope.
12. **Discovery.** `clientProviders` never returns relay providers (old and new
    clients). The client-side validator also skips (does not fail on) a
    `relay` family entry, for robustness.
13. **Dry-run preview** (admin-only): given relay, client, method and path,
    return whether it is allowed, the matched entry, the upstream URL, and the
    outgoing managed headers with secrets masked. It never contacts the
    upstream. Used by the UI's "what happens to a request" panel.

## Admin UI

- **Add provider → Relay** form: name, upstream URL, client token header
  (+prefix), upstream key header (+prefix) and secret value, fixed headers,
  per-client header names, allow entries (one per line), rate limit.
  Empty allow list cannot be saved. Copy uses the pitch above.
- Provider list groups relays under **Relay**.
- **Access** tab for a relay: per-client value inputs per slot; approving or
  changing a value re-approves that client with the entered values.
- Client handoff shows base URL, which header carries the token, and which
  headers the proxy sets (values for this client).
- Dry-run panel on the relay page.

## Docs

New section in `docs-site/content/guides/credential-proxy.md`: "Relay any
HTTPS API" — what a relay is, the restrictions above, browser isolation,
per-client values, rate limits, history behaviour, and a Discourse YAML recipe
(fixed `Api-Username`, then per-client). State the residual risks plainly:
endpoints that mint credentials let a client outlive revocation; path rules
cannot see bodies (GraphQL/RPC); absolute upstream URLs in responses bypass the
proxy.

## Out of scope (later)

Deny rules (needs subtree-root and encoding semantics), same-origin redirect
rewriting, per-relay body limits, WebSocket relays, relays with subpath rules.

## Phases

1. Backend: family + validation (1–4, 8, 9), response hardening (5), 304 fix,
   discovery exclusion (12), history (10), rate limit (11).
2. Backend: per-client values (6, 7) incl. migration, approval/manage APIs,
   dry-run endpoint (13).
3. Frontend + docs.
