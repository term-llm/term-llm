# Credential proxy: remove inherited request headers

Status: implemented

Implemented the alternative to the vendor-specific filter in [PR #1486](https://github.com/term-llm/term-llm/pull/1486). The snapshot owns a `forwardhttp.HeaderFilter`; `dispatch` applies it to inherited headers and declared trailers. The Admin editor lives in `frontend/proxy/request-header-rules.ts` and expands to show up to twelve draft lines. Verification used controlled upstreams and browser fixtures, not the reporter’s deployment. The triggering field remains unknown.

## Why this matters

An operator should be able to put the credential proxy behind a company gateway without also sending the gateway's user identity, client IP or access assertions to every provider. Today the proxy can replace a client's credential with a provider key while still forwarding metadata about how that client got into the company network.

```text
Client → company gateway → credential proxy → external provider
         adds X-Employee   swaps credentials   receives X-Employee too
```

The problem is the last hop. The gateway added `X-Employee` for the service behind it. The external provider is a different recipient. Even a successful `200` can mean that an internal identifier reached a service that had no reason to receive it. Conversely, an upstream may reject a request carrying metadata from an unrelated gateway.

The proxy already strips standard forwarding headers, cookies and local credentials. It intentionally passes through unfamiliar fields so new client protocols and custom APIs work without a term-llm release. That means a private header such as `X-Employee` survives unless something explicitly removes it. `set_headers` can supply a replacement value for a particular route; it cannot express “never inherit this field on any route”. Setting an empty value still sends a header.

### What prompted this proposal

In [#1486](https://github.com/term-llm/term-llm/pull/1486), an authenticated ChatGPT catalog request returned `200` when sent directly to the proxy but an upstream `403` through a Cloudflare Tunnel hostname. After the reporter removed a group of inherited headers, the published request returned `200` and a synthetic chat succeeded. They did **not** isolate the triggering field. That is evidence of an interoperability problem in one deployment, not evidence that all Cloudflare headers are harmful.

To narrow the set, compare synthetic requests without sharing credentials or captures. Prefer an existing ingress setting when one is available. The independent reason to support removal here is that operators cannot always control what their gateway adds, yet they are responsible for what leaves the proxy.

## Why this design

**Let operators name the headers that should stop at their proxy.** Provide one optional, proxy-wide list, empty by default. Keep the existing mandatory protections. Apply the extra rules only to inherited fields, before adding trusted upstream headers. This lets an operator discard an incoming identity assertion while still supplying a different, explicitly configured credential of the same name to a provider.

| Alternative | Why not choose it? |
| --- | --- |
| Require removal at the gateway | Prefer this when possible, but some gateways restrict it. Cloudflare's [Transform Rules](https://developers.cloudflare.com/rules/transform/request-header-modification/) cannot remove most `CF-*` or `X-CF-*` fields. Requiring another reverse proxy just to delete headers makes deployment harder. |
| Automatically strip known gateway headers | Every new gateway or private header would require another release. Namespaces also overlap: `CF-*` would drop `cf-aig-metadata`, a legitimate per-request field for Cloudflare AI Gateway. |
| Forward only known application headers | This reverses the compatibility promise for arbitrary relays and custom providers. Every new API header would need prior approval or a product change. |
| Configure removal on each route | The gateway sits in front of the whole deployment. Repeating the same rule on every route makes it easy to miss a relay or a newly added provider. |
| Offer YAML only | This is smaller. But an operator using the default UI-managed mode would have to replace route configuration to change one list. A dedicated Admin form can save just that list. |

**Trade-off:** the proxy cannot tell whether the gateway or the original client supplied a field. A global rule removes both, on every ordinary route. Use narrow names if some upstreams depend on related headers. An empty default avoids breaking existing clients but also means an upgrade alone will not resolve the reported `403` or remove private metadata. Native tunnels are exempt because the gateway cannot add headers inside the tunnel's encrypted request.

**Success looks like this:** an operator adds `X-Employee` once. Existing providers, relays and a provider created next week no longer receive that incoming field. An unrelated client header still passes through, and explicitly configured upstream values still work. No client changes, grant renewals, restart or term-llm release are needed for the next gateway header.

**Why offer presets in the editor?** Operators often know “we use Tailscale Serve” or “this only fails behind Cloudflare” but not the wire names. A few shortcuts save that research. They are examples that insert ordinary text, not vendor policies the proxy maintains. A deployment we have never heard of works through the same text field. Updating a shortcut in a future release cannot change a running installation.

Out of scope: vendor detection or vendor-specific forwarding code, saved preset IDs, a comprehensive gateway catalog, route exceptions, regexes, new CLI flags, public management/client settings, logging or dependency changes.

## Operator experience

**Admin → Request headers**, a directly visible, compact card alongside configuration download/import. Not under provider Connection, Client config or individual relays. Use the existing standalone DOM controls and typography, no new tab or framework.

```text
Request headers
Remove incoming headers from all provider and relay requests, except
native tunnels. The proxy adds its own configured headers afterwards.

Add a preset
[+ Cloudflare Tunnel / Access]  [+ Tailscale Serve]
[+ AWS ALB sign-in]             [+ Google IAP]
Adds names to the list below. Review or edit them before saving.

Headers to remove
┌──────────────────────────────────────────┐
│                                          │
│                                          │
│                                          │
└──────────────────────────────────────────┘
One per line, ignoring case. Use X-Edge-Trace for one name or
X-Internal-* for a prefix. Leave empty to clear the rules.
Broad patterns can remove headers your upstream needs.

[Save header rules]  [Discard changes]
```

### Quick add, not a mode switch

Use four small, wrapping buttons. No setup wizard, dropdown or vendor selection required. Someone troubleshooting the original report can open **Admin → Request headers**, choose **+ Cloudflare Tunnel / Access**, inspect the inserted lines, then **Save header rules**. Someone with a custom gateway can simply type. Nothing is selected or added by default.

| Button | When it helps | Rules inserted into the draft |
| --- | --- | --- |
| [Cloudflare Tunnel / Access](https://developers.cloudflare.com/fundamentals/reference/http-headers/) | Requests behave differently behind a tunnel, or carry visitor details and [Access identity](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/). | `CF-Connecting-IP`, `CF-Connecting-IPv6`, `CF-Pseudo-IPv4`, `True-Client-IP`, `CF-IPCountry`, `CF-Ray`, `CF-Visitor`, `CF-Access-*` |
| [Tailscale Serve](https://tailscale.com/kb/1312/serve) | A private service receives a user's login, name, profile photo URL or app capabilities that the provider doesn't need. | `Tailscale-User-Login`, `Tailscale-User-Name`, `Tailscale-User-Profile-Pic`, `Tailscale-App-Capabilities` |
| [AWS ALB sign-in](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/listener-authenticate-users.html) | The load balancer passes sign-in tokens, user claims and identity to the proxy. | `X-Amzn-Oidc-Accesstoken`, `X-Amzn-Oidc-Data`, `X-Amzn-Oidc-Identity` |
| [Google IAP](https://cloud.google.com/iap/docs/identity-howto) | Identity-Aware Proxy passes a user's email, ID and signed assertion. | `X-Goog-Authenticated-User-Email`, `X-Goog-Authenticated-User-Id`, `X-Goog-IAP-JWT-Assertion` |

These are documented examples, not a claim that every deployment emits these fields or that these four products cause 403s. The Cloudflare shortcut deliberately avoids `CF-*`: it leaves AI Gateway application headers and loop markers such as `CF-EW-Via` alone. It is narrower than the workaround in #1486, not a guaranteed fix.

- **Add, don't replace.** Append missing entries to the current draft, preserving unsaved text, order and spelling. Compare trimmed names case-insensitively. Skip entries already covered by a valid existing prefix. Never delete a narrower manual rule when adding a broader one. Presets can be combined; repeated clicks are harmless.
- **Show the result.** Keep the list visible. Announce a short status next to the buttons, e.g. “Added 3 Google IAP rules. Review and save to apply.” or “Already covered. No changes.” If adding would exceed 32 nonblank entries, add nothing and explain how many spaces are needed. No network call on add. Use real non-submit buttons with accessible names and keyboard focus; wrap on mobile.
- **Easy reversal.** Remove any line manually. **Discard changes** restores the last loaded list without a request; disable it while unchanged or saving. Neither adding nor discarding changes live traffic. Only **Save header rules** applies the final list. No preset badges or switches: once added, the rules are ordinary editable text.

### Editing and file-managed mode

- Start with a truly empty box. Keep the examples in the persistent hint, not the input. Label the textarea, associate the hint via `field()`, disable spellcheck, allow keyboard editing and wrap long names on narrow screens. No chips, modal, automatic saves or live traffic preview.
- Display saved entries in order. Ignore blank lines and trim surrounding spaces/tabs on input. Leave the list empty and save to clear additional rules. Disable Save while unchanged or in flight. On failure keep the draft and use the existing focused, live error status. Identify the offending nonblank **entry**, not line, by number and reason; never echo a pasted value. A stale revision requires explicit refresh, no retry. As with the import form, drafts last until navigation or a page refresh; never persist them in browser storage.
- On success refresh from state, restore focus to the card and announce “Header rules saved. Applies to new requests.” If refresh fails after a successful write, distinguish that from a failed save. Respect `hasProtectedToken()` before saving and again before refreshing if a key was issued in the meantime. Don't dismiss a one-time key to redraw the card.
- In `--config` mode omit the preset and edit buttons. Show the active list as read-only text, or “No additional headers removed.” Show “Edit strip_request_headers in your proxy YAML, then choose Reload file.” Reuse the existing reload action. Link to the same example lists in the guide for file-managed operators. A failed reload leaves the displayed active rules in effect.
- Update the Admin intro, download/import descriptions, confirmation and success/guard messages that imply “routes only”. Tell operators: “Import replaces header rules only if strip_request_headers is present. An empty list clears them.” Keep route grant warnings. Do not expose header values or add a per-request log.

## Configuration contract

Top level in the **proxy server's** `--config` file or Admin YAML, not a client's `proxy:` block. Generic example:

```yaml
strip_request_headers:
  - X-Edge-Trace
  - X-Internal-*
```

- Exact HTTP field names or a nonempty prefix with a single trailing `*`. ASCII case-insensitive. No glob language, commas, values, bare `*`, embedded or repeated stars. Use `httpguts.ValidHeaderFieldName` on the literal part and check the star syntax separately (`*` itself is an HTTP token character). Do not use the upstream **set** validator to validate **removal**. Reject blank entries, case-insensitive duplicates, more than 32 entries or entries longer than 128 bytes. Allow overlaps; order has no effect. Preserve spelling and order for editing. Use bounded, indexed diagnostics, e.g. `strip_request_headers entry 2: use a name or a single trailing *` (one-based entry numbers).
- Preserve standard loop markers: reject rules that would match `CDN-Loop` or `Via`, including by prefix, by testing both names against the same matcher. This is not a header firewall: the client and the ingress are indistinguishable here. A rule removes **all incoming values** of a matching name. Broad rules can disrupt protocol or application behaviour. Proxy-generated transport fields and configured headers can still be present upstream.

| Operation | Header rules |
| --- | --- |
| New installation / existing DB without rules | Empty. No forwarding change. |
| Save header rules | Replace just this list. `[]` clears. |
| Save routes or other settings | Preserve active list, including for older route editors. |
| Admin YAML import | An explicit list replaces; `[]` clears. Omission preserves deployment policy so an older route file cannot silently disable it. |
| Admin YAML export | Always write the list, even `[]`, so export/import can reproduce the setting. Include names only. |
| Operator file startup / Reload file | Complete file is authoritative. Omission means empty. |

Reject YAML null (including a key with no value) rather than silently clearing rules. Document that older binaries with strict YAML parsing reject this key; remove it from exports for those versions. An older DB-mode writer may discard the setting on save.

## Implementation slices

**Size constraint:** the parent `internal/app/proxy` directory has 14,976 non-test lines at `50a2f20c` and no oversized-package allowance. A new file in that directory does not buy headroom. Keep HTTP-only work in `forwardhttp`; as part of slice 2 move the existing outbound trailer preparation and header rewrite logic there alongside the matcher if needed, with route decisions supplied by the parent. Keep admission/auth and snapshot ownership in the parent. Run `make complexity` after each slice; do not change the baseline or compress code to fit.

1. **Compile once, remove only on the outbound copy.** Add `Config.StripRequestHeaders` with `strip_request_headers` YAML/JSON tags in `internal/app/proxy/config.go`. Compile a small immutable exact-name set and prefix list in `forwardhttp` during `compileWithDiscovery`, before resolving upstreams. Store the matcher on the snapshot, not on each route. Empty matcher returns immediately. Iterate actual keys, case-fold once per key and use `delete(h, key)`; never inspect values. No regexes or per-request config reads.
2. **One boundary for both route families.** Pass the admitted snapshot's matcher to `stripRouteHeaders` in `route_rules.go`, before the relay early return. `server.go:dispatch` calls it on the safe trailer clone and on `pr.Out.Header` in `ReverseProxy.Rewrite`. Keep existing mandatory stripping, caller auth, route selection, duplicate and relay admission checks unchanged. Only surviving trailer names can be populated at EOF. Do not edit the original request, response, body or query. Apply to normal HTTP, SSE, subpath rules, relay traffic and WebSocket handshakes, not WebSocket frames. Configured provider/route headers, approved relay values, account credentials and signing still apply afterwards. Keep native CONNECT unchanged: mapped inner API requests re-enter `forward` in `claude_forward.go`; select the empty extra matcher for the existing `claudeForwardScopeKey` context on **both** strip calls. An ingress cannot insert HTTP fields into that inner TLS request. Do not filter admin requests, probes outside dispatch or the existing inbound debug preview.
3. **Reuse revisioned configuration.** Return `strip_request_headers` as a list (empty `[]`) from authenticated `GET /_proxy/api/state`. Add a narrow `PUT /_proxy/api/strip-request-headers` with `{revision, strip_request_headers}`; require an array, reject absent/null, accept `[]`. Follow `updateDefaults` in `provider_admin.go`: `readJSON`, lock, `checkConfigEdit`, copy snapshot config, replace just the list, reuse `commitProviderEdit` and `snapshot.recompile`. Keep current SRV pins, money settings, grants and secrets. No schema migration, second store, new auth path or authority fingerprint change. A rules-only save changes the revision once and affects future admissions, not already admitted requests or established sockets. Existing config validation, transaction failure and 409 handling stay authoritative.
4. **Keep existing writers safe.** `admin.go` reconstructs `Config` for `PUT config`; this is not the header editor. Make “preserve current rules” explicit for that writer and for imports that omit the field, then copy from the active snapshot only under the revision lock. Keep replacement intent distinct from the zero value of a new `Config`. Use the existing YAML node walk in `decodeConfig` to reject null; verify `[]` decodes as present. File startup/reload uses the normal independent full config path. Validate file rules before `bootstrapAccounts` can write any account data. Check other config-copying paths and YAML export. Do not make the browser round-trip unrelated settings to save the list.
5. **Wire the card and help.** Add the state field and typed mutation in `frontend/src/api/proxy-client.ts`. Render in `frontend/proxy/admin.ts` before the file-mode return using `dom.ts` helpers, a focus key and existing refresh/announcement conventions. Keep the four static examples and a small, testable draft-merge function in `frontend/proxy/request-header-presets.ts`, separate from provider setup presets. No API, database or YAML representation for preset names. Keep syntax validation authoritative on the server. Update `frontend/README.md` and the deployment, import/export and forwarding parts of `docs-site/content/guides/credential-proxy.md`.

### Troubleshooting: provider returns 403 only behind a tunnel

Link to the deployment guide from the forwarding section. Compare direct and published requests with synthetic data and a controlled upstream. Start with ingress documentation. If a private debug capture already exists, **Requests → View header summaries** compares bounded inbound and upstream previews; a removed name may still appear on the inbound side. Explain truncation and later substitutions. Do not recommend routine capture: bodies can contain unredacted secrets.

[Cloudflare Request Header Transform Rules](https://developers.cloudflare.com/rules/transform/request-header-modification/) cannot remove most `CF-*` or `X-CF-*` headers; `CF-Connecting-IP` is a documented exception. Document the four editable shortcuts for YAML users. Separately show the PR's **broader** workaround for comparison, not as the default shortcut:

```yaml
strip_request_headers: ["CF-*", "X-CF-*", "True-Client-IP"]
```

Explain that this also drops client-supplied AI Gateway headers such as `cf-aig-metadata` on every route. Prefer exact names or narrower prefixes such as `CF-Access-*` when those other headers are needed. The proxy cannot infer which hop supplied a field. Operators can still explicitly configure upstream headers separately. Restrict vendor names to the optional editor shortcuts, their tests and documentation. The forwarding code must behave identically for a typed rule and the same rule added with a shortcut.

## Verification before shipping

- Table tests: empty matcher, exact and prefix boundaries, mixed case/noncanonical map keys, multiple values, overlaps, invalid names/star syntax/duplicates/limits, protected loop fields and non-echoing errors. Show default pass-through of unfamiliar headers including application headers.
- Mock upstream on a provider and relay: matched headers and declared trailers absent, unrelated headers and safe trailers retained, configured same-name replacements appear once, credentials/identity intact. Keep a catalog-style regression for #1486 with rules enabled and a control with them off. Exercise duplicate rejection, native scope, WebSocket handshake and subpath routes without changing admission policy.
- State/save/restart, stale revision, invalid config and failed commit/reload leave previous rules active. Cover unrelated `PUT config`, other edits, YAML omit/null/replace/clear/export (including an empty export into a nonempty installation), file-mode write rejection, unchanged grants and SRV pins, and an in-flight request across a save. No exposure in client discovery.
- Preset tests: check all four lists, preserving manual edits, mixed-case duplicates, overlapping prefixes, combining presets, repeat clicks, limit handling, accessible announcements and discard. Adding a preset never submits. Edit one inserted line, save and reload; only the edited list survives. The Cloudflare shortcut must leave `cf-aig-metadata`, `CF-EW-Via` and `CDN-Loop` alone. Confirm file mode offers no mutating controls.
- Frontend DOM/API tests: blank initial state, save/clear, failure and conflict draft retention, refresh/focus, protected token, file-mode display and corrected import copy. Extend `frontend/e2e/proxy-layout.spec.ts` for desktop/mobile keyboard use and overflow. Verify with mock state, not a live provider.
- During implementation run `make test PKG='./internal/app/proxy/...'`, frontend format/lint/typecheck/tests, `make frontend`, proxy desktop/mobile Playwright checks per `frontend/README.md`, `make check-changed`, `make check-changed ARGS=--all`, `make plans-lint` and `make complexity`. Review diffs; keep #1486's unrelated Go and dependency updates separate.
