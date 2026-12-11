# agy-bin: remove legacy mode, keep shared-login proxy on ACP

Status: in-progress

## Goal

Delete the legacy `safe: false` agy-bin implementation (clibin `AgyBinProvider`
plus the `internal/agyproxy` TLS rewrite proxy). The ACP provider
(`internal/llm/providers/agyacp`) becomes the only agy-bin implementation.
Proxy-bound agy-bin configs (shared-login term-llm proxy, discovered through
`proxy:` and signalled by `TERM_LLM_AGY_PROXY_ROOT` in provider Env plus
`ProxyBinding`) must keep working by running the same unmodified `agy acp`
with its network routed directly to the upstream term-llm proxy and a
proxy-issued placeholder identity seeded into a private home.

The proxy-bound path is explicitly outside the "designed to comply with the
Antigravity terms" claim of safe mode (the proxy holds/refreshes the real
token). It is extremely opt-in. Docs must say so plainly. Unbound configs keep
every safe-mode invariant in `plans/agy-bin-safe-mode.md`.

## Decisions (made by the user)

1. **Direct upstream (option B), no local relay.** agy's `HTTPS_PROXY` points
   straight at the upstream proxy CONNECT origin from
   `proxyclient.PrepareAgyNativeProxy` (URL carries scoped Basic credentials;
   never log it). Trust comes from `AgyNativeProxy.WithSystemTrust()` (system
   roots for the public HTTPS proxy origin + the upstream name-constrained
   interception CA), exactly as `internal/app/proxyrun/agy.go` does. On macOS
   the mandatory `sandbox-exec` profile (`proxyclient/agy_worker.go`) currently
   allows only localhost outbound; add a bound-ACP variant that additionally
   allows outbound to the proxy origin's port (sandbox `remote ip` filters only
   accept `localhost` or `*` hosts, so `*:<port>`), keeping every Keychain
   denial. Keep localhost allowed (MCP bridge).
2. **`safe: false` is a warning at most.** Accept it, emit a one-time
   deprecation warning that legacy mode was removed and ACP is used, and run
   ACP. `safe: true` is accepted as a no-op. `safe` remains agy-bin-only.
3. **Placeholder identity: reseed on every agy process start and leave it.**
   No removal on exit (several processes share the bound app-data dir).
   Atomic writes via the existing `SeedSharedIdentity`.

## Changes

### 1. Bound route for agyacp
- Add an injection point to agyacp (e.g. `agyacp.NewWithRoute(model, env, route)`
  or an option) for a launch route interface supplying: root directory, process
  environment, command wrapper (binary/args), and per-start preparation. Keep
  `agyacp` itself free of `proxyclient`/`mitmca` imports (the import guard test
  `import_guard_test.go` must keep passing; update its wording if
  `agyproxy`/`cliwire` no longer exist). Implement the route in a new
  subpackage (e.g. `internal/llm/providers/agyacp/agybound`) that uses
  `proxyclient`. Needs a `doc.go` and `make pkgmap`.
- Per process start (main, ephemeral, usage, models): resolve the binding
  (`proxyclient.ResolveAgyNativeBinding(root)`), `AgyNativeStateDir`,
  `PrepareAgyNativeProxy`, require `HasSharedIdentity()` (else error telling the
  user the proxy operator must enroll; no direct fallback), `WithSystemTrust()`,
  `SeedSharedIdentity(<root>/home)`, env from
  `proxyclient.AgyNativeEnvironment(ambient, <root>/home, proxy)`, plus
  `SSH_CLIENT=term-llm-private-home` on darwin (file token storage), and the
  darwin sandbox wrapper. Run `CheckAgyNativeWorkerVersion` (or equivalent)
  once per provider/root before first use.
- Root: bound root is `<AgyNativeStateDir(root, token)>/acp` (private dirs,
  same layout as `agyacp.Root()`: `home/.gemini/antigravity-cli`, `sessions`,
  `neutral` with its own git root, `locks`). The seeded identity file lives at
  `<root>/home/.gemini/antigravity-cli/antigravity-oauth-token`, which is the
  app-data dir agyacp already passes via `--app-data-dir`.
- Usage/models auxiliary commands set `HOME=<root>/home` on every OS in bound
  mode (unbound keeps the current darwin keychain behaviour).
- Model cache: bound mode uses a binding-specific cache key or skips cache
  writes (legacy skipped); never pollute the personal catalog.
- History deletion / owner-less GC must also cover bound roots (or document why
  not).
- `ValidateEnvironment` / `RefusedRouteEnvironmentNames`: stop refusing
  `TERM_LLM_AGY_PROXY_ROOT` (it is the binding signal; an unregistered root
  fails closed in `ResolveAgyNativeBinding`). Keep refusing
  `TERM_LLM_CLI_WIRE_TRACE`. Bound env must not inherit user HTTP/TLS proxy
  overrides (AgyNativeEnvironment already whitelists).
- `term-llm agy-login` refuses bound configs with a clear message (the proxy
  supplies identity). Operator enrollment stays `term-llm proxy run agy -- acp --login`.
- Auth-required errors in bound mode should point at the proxy operator, not
  `term-llm agy-login`.

### 2. Config and factory
- `factory.NewAgyProvider`: always ACP; bound route when the config has a
  binding (`TERM_LLM_AGY_PROXY_ROOT` in Env, or `ProxyBinding`). Remove
  `legacyAgyStateAdapter`. ACP importer already resets foreign/legacy state.
- `RefreshAgyModelsIfStale`: ACP only, bound-aware cache.
- `config`: remove `AgySafeEnabled`, `hasAgyProxy`, `validateSafeProxy` (or
  reduce to what is still needed); `safe: false` warns (decision 2). Update the
  `Safe` field comment, `providerspec` field metadata, and generated docs
  (`make docs`).

### 3. Auxiliary call sites
- `internal/app/usage/agy_bin.go`, `agy_bin_proxy.go`: route all agy usage
  through the ACP provider (`agy usage --json`), bound or not; keep
  `redactAgyProxyToken` for bound errors; source label "Live through credential
  proxy" when bound.
- `cmd/completion.go`: `refreshAgyBinModelsForCompletion` → factory.
- `internal/llm/provider_availability.go`: drop `clibin.AgyBinHasCredentials`;
  bound = registered binding; unbound = existing safe availability logic.
- `internal/app/models`, `internal/app/agent/spawn_models.go`: already via
  factory; verify.

### 4. Delete legacy
- `internal/llm/providers/clibin/agy_bin*.go` (+ tests), the agy case in
  `cli_proxy.go`, agy assertions in `internal/llm/clibin_hooks.go`, agy wire
  audit hooks, `clibin.AgyVersionAtLeast` (callers use
  `proxyclient.AgyVersionAtLeast`).
- `internal/agyproxy` entirely (only clibin imports it outside tests; verify).
- Legacy-only tests in `cmd/`, `internal/app/usage`, `internal/app/serve`
  (`spawn_agy_*`, `serve_agy_*`), `internal/llm` etc.: delete or port to ACP.
- Unchanged: proxy server (`internal/app/proxy`), `internal/app/proxyrun`,
  `internal/proxyprofile`, `internal/proxyclient` (except the new sandbox
  variant/helpers).

### 5. Docs and plans
- Provider reference in `docs-site/content/`: one agy-bin mode; `safe` is
  deprecated/ignored; proxy-bound section with the compliance caveat.
- `plans/agy-bin-safe-mode.md`: note legacy removal; phase-5 default-flip gates
  superseded.

### 6. Tests
- Fake ACP agent with a bound route + fake discovery (`httptest` TLS server
  for the proxy discovery/bootstrap): env (HOME, proxy vars, SSL_CERT_FILE
  bundle, no inherited proxy overrides), seeded placeholder file reseeded each
  start, separate root, darwin wrapper/sandbox profile contains the proxy port
  and Keychain denials, cross-root state resets, unregistered root fails
  closed, missing shared identity fails closed.
- Config: `safe: false` warns and selects ACP; `safe: true` + binding works.
- Usage: bound usage path and token redaction.

## Verification
- `gofmt`, `make check-changed`, `make check-changed ARGS=--all`,
  `make complexity` (then `make complexity-baseline` for shrinks only; review
  ledger diff), `make docs`, `make pkgmap`, `make plans-lint`.

## Live checks still required (cannot run in CI)
1. Server allowlist `agyNativeAPIRequest` (`internal/app/proxy/native_provider.go`)
   may reject v1internal endpoints that ACP agy 1.5.25 uses; run a real bound
   ACP turn against a proxy and add any missing endpoints.
2. Alias lifetime ≤1h vs long-lived ACP processes: confirm refresh through the
   proxy's OAuth interception (force a short `expires_in`), including two
   concurrent bound processes where one refreshes while the other starts and
   reseeds `antigravity-oauth-token`.
3. macOS: `agy acp` with custom agent + MCP against a hostname proxy URL under
   the bound sandbox profile (confirm `/private/var/run/mDNSResponder` suffices
   for DNS resolution and whether `agy`'s runtime issues direct port-53 lookups)
   and file-token storage.

## Implementation notes

- `agyacp` is now the only provider. The clibin print path, loopback TLS rewrite
  proxy and their fixtures/hooks are removed. `safe` is an agy-only compatibility
  field: `false` warns once; neither value selects a different implementation.
- The factory injects `agybound.Route` only for an explicit, exact registered
  binding. Each launch authenticates discovery, requires shared enrollment,
  installs system + constrained proxy trust, reseeds the private file atomically,
  and connects directly to the upstream proxy. Version probing is once per
  provider and its clones, under the same worker isolation. The macOS sandbox
  allows `/private/var/run/mDNSResponder`, loopback, and the proxy port (`*:<port>`),
  not a host-specific exception.
  The personal implementation does not import the proxy/trust code.
- Inference, ephemeral/forked helpers, `agy usage --json`, `agy models` and
  conversation cleanup share the same route. Bound catalogs are cached under a
  key derived from the bound store path (route + caller,
  `agyacp.BoundModelCacheKey`), so shell completion works for proxy users;
  offline pickers never fall back to the personal catalog. Completion refreshes
  back off for 10 minutes after a catalog refresh attempt (once config/proxy
  discovery succeeds), and a config/discovery load failure skips completion
  refreshes rather than falling back to the personal catalog. Cross-root and
  legacy state replay instead of resuming. History deletion checks personal
  and currently registered roots, not arbitrary old cache directories;
  owner-less GC runs per active root. Placeholders are left in the account's
  shared app-data directory on exit.
- Integration details: `agy-login [provider]` can disambiguate named profiles;
  bound profiles direct the user to operator enrollment. Both setup surfaces
  check only for the personal binary, not a token file or Keychain entry.
  The proxy server and standalone launcher are unchanged; the server's opt-in
  installed-binary fixture was ported because it constructed the deleted provider.
- Automated coverage uses a TLS bootstrap fixture and the fake ACP agent; it
  does not establish live service or macOS interoperability. The three live
  checks above remain open, so the plan stays **in-progress**.
- Verification on Linux/amd64 (Go 1.27.4): `make check-changed` and
  `make check-changed ARGS=--all` passed, including the nested-module and
  frontend checks. Focused `-race` coverage passed for bound subprocesses,
  usage and credential redaction. The darwin/arm64 worker packages cross-built;
  the macOS sandbox and a real agy/proxy were not exercised here.
