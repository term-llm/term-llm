# agy-bin safe mode (ACP, no traffic interception)

Status: in-progress

**Superseded rollout:** [agy-bin legacy removal](agy-bin-remove-legacy.md)
removed the legacy mode and the phase-5 default-flip gates. Personal ACP
retains the invariants below; explicitly bound ACP uses a separate upstream
proxy route and is outside the personal compliance statement. The following
records the original rollout.

Phases 1–5 were implemented: `safe` defaults to `true` when unset, except for
proxy-bound `agy-bin` configs where unset `safe` defaults to `false`; an
explicit `safe: true` always wins (and refuses proxy bindings), and explicit
`safe: false` retains the unchanged legacy implementation. Review hardening is
implemented: neutral is now a real git root containing only `.git`, validated
before every spawn, so agy cannot load ancestor agents/rules/AGENTS.md. Git is
required on PATH. No legacy agy/proxy implementations were changed.

The fable/neon findings are addressed with regressions: whole short provider
notices only on tool-free turns with settled retry state; lock-free notification
delivery and bounded cancel; exact registered-tool permissions; failed/completed
flush and sibling execution cancellation; configured proxy/TLS/runtime env
refusal; error-preserving resume/list pagination; foreign-state replay; shared
best-effort CLI/TUI/rollback deletion and owner-less GC; agy-specific truncation
markers; config-aware availability; original legacy usage key/error prefix and
fixture-backed safe usage; process-exit resource release, generation-fenced idle
timers and a separate bounded ephemeral lane; per-turn developer context in the
prompt; lossless image/error formatting; seek/bounded spill reads and single-pass
prompt budgeting; fork ownership persistence and capability checks; advertised
ConfigOptions; and a separate safe model cache namespace.

Implementation notes/deviations: completion refresh enters a factory facade;
the original clibin helper remains legacy-only to avoid an import cycle. CLI
restart recovery also uses term-llm-owned manifests because ask does not persist
provider-state blobs. Oversized ephemeral prompts remain refused because their
required empty MCP config cannot serve read_spill. The process budget is four
main processes plus one context-queued ephemeral process, not four total. Native
cleanup is best-effort and never blocks deleting term-llm history; active owners
are not destructively cleaned. Owner-less profiles are collected after 24 hours.
The import guard protects direct safe-provider imports (shared core already
links config/proxy support); tracing logs lifecycle/bridge metadata, not private
model frames. Engine tests use the engine directly to avoid a testutil cycle.

Final reviewed binary live verification passed on macOS agy 1.5.25: term-llm
read_file, native session/resume after CLI process restart, an image prompt, and
a 13,320-byte result recovered through read_spill. A hostile agent, rule and
AGENTS.md were placed in the parent of the actual neutral directory: no canary
appeared, read_file executed normally, and the reported tools excluded
run_command. Neutral contained only `.git` and git reported it as its own root.
Official safe usage (two quota groups) and model listing (eight base models)
also passed. The exact final commands and assertions are in
`tmp/agy-safe-review-live/run-final.sh`; logs are adjacent (scratch, not committed).
An earlier larger read_file fixture hit the tool's existing 20 KB source cap;
the final fixture isolates the provider's 9 KB budget without changing that tool.

Remaining platform observations: Linux file-token usage, agy cleanup while an
external process holds a conversation, and expiring shared-token refresh over a
day. The default-flip gates remain open. See the implementation report for
checks, per-review-item coverage and the unchanged canonical-name validation of
the usage CLI (named profiles are supported by LiveReportWithConfig).

Revised after review by fable-max and astra-max (both kept ACP). Phase-0 probes
were run on agy 1.5.25 on 2026-12-06: macOS, plus Linux in an OrbStack Debian
container with a real login. Results are in "Probe results". Probe harness:
`tmp/acpprobe/probe2.py`; traces are in `tmp/agysafe/` (scratch, not committed).
The probes used `internal/agyproxy` only as a local trace recorder; safe mode never
does.

## Goal

Add `safe: true` to the `agy-bin` provider. Safe mode runs the unmodified agy
harness only through interfaces that the Antigravity terms (section 6, revised
2026-11-30, reworded 2026-12-04) and the 2026-12-01 FAQ name as permitted. In
safe mode, term-llm:

- never intercepts, decrypts, rewrites or proxies agy's traffic;
- never reads, copies, holds or refreshes an Antigravity credential;
- never builds or replaces agy's model requests.

The existing implementation stays byte-for-byte unchanged and becomes
`safe: false`. Safe mode ships opt-in, then becomes the default once it passes
the gates in phase 5. Docs say "designed to comply with the terms; not confirmed
by Google".

## Terms and the current path

Section 6 prohibits: (a) "using entitlements or credentials (such as OAuth
tokens) provided by the Antigravity service directly within third-party software,
tools, or services outside the official Antigravity runtime"; (b) "modifying or
bypassing the Antigravity runtime, or repurposing the Antigravity harness to act
as a raw model proxy for an external agent loop or inference backend"; (c)
"sharing, pooling, or reselling individual entitlements across multiple users".

It permits "running the unmodified Antigravity harness through its supported
interfaces—such as wrapping it with a third-party user interface (e.g., via agent
client protocol), calling it as a tool or subagent from another harness, using
the Antigravity CLI in headless mode, or configuring it through supported
customization and extension mechanisms (such as custom agents, MCP servers,
skills, rules, hooks, plugins, or supported prompt extensions)".

| Current mechanism | Rule |
|---|---|
| `internal/agyproxy`: TLS interception, tool and harness-text removal, output, prompt and image restoration | (b) modifies the runtime's model requests |
| Catalog and model observation in `agyproxy`; `cliwire` wire audit | Read-only, but still interception. Excluded. |
| Shared-login proxy (`internal/proxyclient`, bound route `agyProxyRootEnv`) | (a) the proxy holds and refreshes the token; (c) when shared |
| `copyCredentials` and the keychain symlink into private HOMEs | Grey: term-llm reads and moves the token |
| Custom agent with `excludeDefaultComponents: true` and the system prompt in the user message | Permitted mechanisms, but it replaces agy's harness prompt entirely, which is the shape (b) most plausibly targets |

## Operating contract (why safe mode is not a raw model proxy)

These invariants are enforced in code and tests, and cited in the docs:

1. **agy owns inference and the loop.** agy builds and sends every model request, runs the tool loop, chooses tools, owns native conversation state and compaction, and applies its own truncation and harness text. term-llm sends user turns through ACP and serves tools through an MCP server registered in agy's config. agy keeps the loop for the whole turn (`Capabilities()`, `agy_bin.go:174`); term-llm never takes control back per tool call, unlike OMP, which parks each MCP call so its own loop can step.
2. **agy's harness prompt is kept.** The custom agent sets `excludeDefaultComponents: false`, and term-llm adds its instructions through ACP's advertised `_meta.antigravity.systemPrompt.append` ("supported prompt extension"). Probed: agy's sections stay first and term-llm's text follows.
3. **agy's own tools are withheld only through the agent definition** (`tools: []`, a documented field). Probed: the request carries `mcp_term-llm_*` plus agy's `list_resources`, `read_resource` and `manage_task`, which are kept as they are.
4. **Permissions are not bypassed.** No `--dangerously-skip-permissions`. agy sends `session/request_permission` before each MCP call; the client allows only `mcp_term-llm_*` and rejects everything else. term-llm applies its own approval inside the tool executor.
5. **Credentials stay inside agy** (see the credentials section). One user and one entitlement per profile.
6. **No silent downgrade.** No automatic fallback to the legacy path. `safe` is read only from local config, never merged from discovered proxy profiles (`config/proxy_discovery.go:334`). The argv is a fixed allowlist:
   ```
   acp --agent term-llm --gemini-dir <session> --app-data-dir <rel>
   ```
   It never includes `--cloud_code_endpoint`, `--override_user_agent_name`, `--add-dir` or the skip-permissions flag.
7. **Import guard.** A test asserts that the safe-mode package imports none of `agyproxy`, `cliwire`, `proxyclient` or `mitmca`.

## Probe results (agy 1.5.25)

| Question | Result |
|---|---|
| Transport | ACP. `systemPrompt.append` arrives byte for byte (headings and code fences intact), user image blocks arrive as `inlineData`, `usage_update {used, size}` gives the context window, and the prompt result gives full token usage. `-p` has none of these without the proxy. |
| Tools for a custom agent | Only `<gemini-dir>/config/mcp_config.json` with `antigravity/alwaysLoad` works. Tools from `session/new` `mcpServers` and from agent-frontmatter `mcpServers` connect but are hidden. Listing MCP tool names in `tools:` makes the agent fail to start. |
| Harness kept versus stripped | Both used the tools correctly and answered from a 7.5 KB term-llm prompt. Keeping the harness adds about 7 KB of system text (mostly cached). No 429s, though the sample was small. |
| Workspace as ACP `cwd` | **Unsafe.** The repository's `.agents/agents/term-llm.md` replaced our agent and gave the model `run_command`. Workspace hooks (SessionStart, PreInvocation, PreToolUse) ran, a workspace MCP server process started, and rules, skills and AGENTS.md were loaded. `additionalDirectories` does the same. |
| Neutral `cwd` with the workspace named in `append` | Safe only with its own git root (see ancestor walk below). The user's global `~/.gemini/GEMINI.md` is not loaded either (private `--gemini-dir`). agy's harness says "Active Workspaces: <neutral>", but a `<workspace>` statement in `append` led the model to the real project paths in 3 of 3 runs. |
| Workspace ancestor walk | **Unsafe without a git boundary.** agy 1.5.25 walks cwd ancestors and loads `.agents/agents/*.md`, `.agents/rules/*` and `AGENTS.md`. A parent shadow `term-llm.md` replaced our agent and exposed `run_command`. `git init -q` inside neutral stopped all three ancestor customizations; the tool set returned to `mcp_term-llm_*` plus `list_resources`/`read_resource`/`manage_task`. Safe mode requires neutral to be its own validated git toplevel, containing only `.git`, before every spawn. |
| `systemPrompt.append` persistence | Not persisted. A `session/load` without `_meta` loses it. `session/resume` with new `_meta` applies the new text. |
| `session/resume` in a fresh process | No history replay. Recalled earlier context. Re-reads `mcp_config.json`, so new tools and a new MCP port take effect. About 1.7 s. Tool-set changes therefore need no `tools/list_changed`. |
| MCP tool-result size | Truncated above exactly 10 KiB: 10,240 bytes passed, 10,500 were cut to a preview plus a brain file. |
| MCP tool-result images | Work natively: `functionResponse.parts[].inlineData`, and the model identified the colour. |
| User message size | Cut at about 192 KB in total. Splitting into several text blocks or embedded `resource` blocks does not help. |
| MCP timeout | 180 s by default ("timed out after 3m0s"). The supported `mcp_config.json` field `timeoutSeconds` lifts it: with 300, a 200-second tool completed. 86400 is accepted. |
| `session/cancel` | Settles in about 10 ms in every state. With a tool in flight, agy records "Tool execution was canceled" (term-llm's side keeps running, so it must cancel its own execution). With a permission pending, the tool never runs and the late answer is ignored. When sent at `tool_call_update` `completed`, the result is kept in history and the next call does not run. Mid-generation, the partial text is dropped. The session stays usable afterwards. |
| Concurrency | Several agy processes on one shared app-data directory work, on macOS and on Linux with one file login. |
| Process | About 215 MB RSS per idle `agy acp`. Exits about 0.9 s after stdin EOF. |
| Auth on file-token platforms | `session/new` returns `-32000 "Authentication required"`. `agy acp --login --gemini-dir <dir>` prints a URL and reads the code or redirect URL from stdin; the token lands in `<app-data>/antigravity-oauth-token` (0600) and serves every session directory sharing that app-data. |
| `/usage` over ACP | Not a command; it is sent to the model. `agy usage` and `agy models` have no `--gemini-dir`. |
| Retention | ACP has no delete; `session/close` does not remove a conversation. `HOME=<profile home> agy conversations list` and `clean -y <id>` work on the safe-mode store. |

## Credentials and directory layout

```
<state>/term-llm/agy-safe/                          # durable state dir (not cache), 0700
  home/.gemini/antigravity-cli/   # agy app data: conversations, brain, agy-written token on file-token platforms
  sessions/<id>/config/mcp_config.json              # this session's bridge URL and timeoutSeconds
  sessions/<id>/config/agents/term-llm.md
  neutral/                                          # isolated git root (.git only); agy's cwd and ACP cwd
```

- **Inference:** `agy acp --agent term-llm --gemini-dir sessions/<id> --app-data-dir ../../home/.gemini/antigravity-cli`. Use the real HOME (macOS keychain and desktop keyrings work with no term-llm involvement). Set no `SSH_CLIENT` and create no keychain symlink. Use process cwd = ACP cwd = `neutral/`. Never pass the workspace to agy in any form: `cwd`, `additionalDirectories` or `--add-dir`.
- **Auth required** (`-32000`): term-llm stops the turn and shows the command to run: `term-llm agy-login`. That command execs `agy acp --login --gemini-dir <state>/term-llm/agy-safe/home/.gemini` on the user's terminal. agy runs its own flow and writes its own token; term-llm never opens it.
- **Retention:** when a term-llm session is deleted, term-llm runs `HOME=<state>/term-llm/agy-safe/home agy conversations clean -y <ids>` and removes `sessions/<id>`. No term-llm code walks or reads agy's store.
- **Usage:**
  - macOS and keyring platforms: `agy usage --json` with the real HOME.
  - File-token platforms: `HOME=<state>/term-llm/agy-safe/home agy usage --json`. This is inferred from the token location (its default app-data resolves to the same file) and needs confirming in phase 1.

  term-llm calls no quota API itself.
- **Availability** in safe mode is "agy on PATH". Never call `AgyBinHasCredentials` (`provider_availability.go:51`), which inspects the token and keychain.
- **Legacy copies:** on first safe-mode start, offer (do not force) a purge of `antigravity-oauth-token` copies and keychain links under `<cache>/term-llm/agy-bin/*`. The legacy provider recreates them if `safe: false` is used again.

## Provider structure and dispatch

- New package `internal/llm/providers/agyacp`. clibin has 13,730 non-test lines, and adding the provider would cross the 15,000-line ratchet. It reuses `internal/acp` (already used by `grok_acp.go` and `vibe_acp.go`), extended only as needed. Shared clibin pieces (MCP bridge, tool specs, tool-result formatting, model and effort parsing) move behind small exported APIs without behaviour changes for existing callers.
- One mode-aware constructor used by every construction site:
  - `factory.go:135`
  - `internal/app/models/models.go:215`
  - `internal/app/agent/spawn_models.go:107`
  - `RefreshAgyBinModelsIfStale` (`agy_bin_models.go:17`)
  - the usage paths in `internal/app/usage/agy_bin.go`

  Safe routes are rejected before any legacy proxy setup runs.
- **Provider state.** Both modes share a state key (`serve_runtime.go:330-340`), and `AgyBinProvider.ImportProviderState` errors on foreign blobs, which the engine treats as fatal (`engine/stream.go:24`). The factory wraps the legacy provider in an adapter that drops non-legacy state, without touching legacy code. The ACP importer accepts legacy blobs by returning nil and replaying. ACP state: `{format: "acp", sessionID, sessionDir, systemPromptHash, toolFingerprint, agyVersion, transcriptID, messagesSent, inFlight}`.

## Turn flow

1. **Process.** One `agy acp` per active provider instance, started lazily. In `initialize`, feature-detect `loadSession`, `sessionCapabilities.resume`, `_meta.antigravity.systemPrompt.append` and `promptCapabilities.image`, and refuse to run without them. When the tool fingerprint changes, rewrite `mcp_config.json`, restart, and call `session/resume` (about 1.7 s).
2. **New conversation.** `session/new {cwd: neutral, mcpServers: [], _meta: {antigravity: {systemPrompt: {append}}}}`, then `session/set_config_option` for `model` and `thought_level`. The roster may expose bare or effort-suffixed IDs; handle both. `append` contains term-llm's system prompt and a `<workspace>` block naming the real workspace and explaining that agy's "Active Workspaces" entry is the isolated launch directory.
3. **Prompt.** `session/prompt` with text and image blocks. Map:
   - `agent_message_chunk` → text
   - `agent_thought_chunk` → reasoning
   - `tool_call` and `tool_call_update` → display only (tools run through the MCP bridge and `SetToolExecutor`)
   - `usage_update` → context meter
   - result → usage and stop reason

   agy reports API failures as agent text ending in `end_turn`. Map quota text to a rate-limit error and the ToS-disabled notice to a hard stop.
4. **Permissions.** Answer `session/request_permission`: allow only registered `mcp_term-llm_*` tools for the active non-ephemeral turn (plus read_spill), reject everything else. The request arrives in stream order before the MCP call, which anchors tool-call ordering more reliably than `agyToolLineGrace`.
5. **Inline flush and steering.** After the flushing tool's `tool_call_update` reports `completed` or `failed`, send `session/cancel`. Probed: the result is kept and no further call runs. Await a clean `cancelled` or `end_turn` stop reason, then return to the engine. The next Stream prompts the same session with the queued input. If the prompt has not settled within 5 s, kill the process and resume. User abort also uses `session/cancel`, and must cancel term-llm's in-flight tool execution as well, because agy's cancel does not reach the tool.
6. **Long tools.** Set `timeoutSeconds` in `mcp_config.json` from term-llm's maximum tool runtime (default 86400). term-llm's own tool timeouts stay authoritative.
7. **Resume.**
   - Transcript identity covers image bytes and MIME types, tool arguments and attachment IDs. The legacy hash (`agy_bin_resume.go:290-309`) collapses images and drops tool arguments.
   - Each native session has a single owner. A branched term-llm session gets `session/fork` (advertised) or a fresh replay, never a second writer.
   - Persist `inFlight` before each prompt. If a turn was interrupted, never retry it automatically; follow `agy_bin_resume.go:175-200` and replay fresh.
   - After a process restart, use `session/resume` with the current `_meta` (no replay; tools and endpoint rebind). Use `session/load` only as a fallback, suppressing its replayed history. Check that the session exists with `session/list`.
   - On a mismatch, start a fresh session and replay the transcript, bounded with an explicit truncation marker.
8. **Ephemeral requests** (titles, summaries) run in a separate short-lived process whose `mcp_config.json` has no servers (probed working). The bridge rejects calls whose `_meta["antigravity.google/conversation_id"]` is not the active session.
9. **Lifecycle.**
   - A cap of four main agy processes (each about 215 MB RSS), with LRU kill of idle ones; one separately bounded, context-queued ephemeral slot avoids starving title/summary requests.
   - Kill on idle timeout, runtime eviction (`serve_session.go:211`, `serve_runtime.go:575`), provider change and shutdown.
   - Closing stdin ends agy in about 1 s; use SIGKILL after 5 s.

## Working within agy's limits

| Limit | Safe mode |
|---|---|
| 10 KiB MCP tool-result cap | Budget each result at 9,000 bytes in total (text plus marker, UTF-8 safe, head and tail kept). The full output goes to a session-scoped spill store, and the marker names it. A `read_spill(id, offset)` bridge tool returns chunks within the same budget. If a completed `tool_call_update` `rawOutput` shows agy still truncated, lower the budget and log it. |
| About 192 KB per user message | Phase 2: refuse oversized prompts with a clear error. Phase 4: inline up to about 150 KB, put the remainder in the spill store, and name the `read_spill` ID in the prompt. |
| Invisible Unicode and ESC stripped; extra agy tools; `<USER_SETTINGS_CHANGE>`, the tool-description line and the restart notice | Accepted. No instructions to the model to ignore them. The `<workspace>` block corrects a fact; it does not suppress the harness. |

## Config

```yaml
providers:
  agy-bin:
    type: agy-bin
    safe: true
```

`ProviderConfig.Safe *bool` (`mapstructure:"safe"`) is accepted only for `agy-bin`
in `ValidateProviderCompatibility`, appears in the providerspec field metadata, and
is excluded from proxy-profile merging. `nil` defaults to `true` for normal local
profiles and `false` for proxy-bound configs; explicit `safe: true` always wins
(refusing shared-login proxy bindings), and explicit `safe: false` selects legacy.

## Phases

0. **Probes:** done (see "Probe results"). Remaining checks, to be done during phase 1:
   - `agy usage` with `HOME=<profile home>` on a file-token platform
   - `agy conversations clean` while a process holds the conversation
   - whether agy refreshes the shared file token safely under concurrent processes (needs an expiring token; observe over a day)
1. **Scaffolding:** package, mode-aware constructor across every call site, state adapter, config field, import guard, argv and environment guards, directory layout, and `term-llm agy-login`.
2. **Core:**
   - process start, `session/new`, prompt and stream mapping
   - permissions, MCP bridge with `timeoutSeconds`
   - usage, context window, model and effort
   - resume via `session/resume` with the new transcript identity; the `inFlight` marker
   - ephemeral process, lifecycle cap, error mapping, auth-required path
   - cancel-based inline flush and abort
   - refusal of oversized prompts
3. **Output:** the 9,000-byte budget, the spill store and `read_spill`.
4. **Parity:** prompt attachments through the spill store, fork on branch, retention through `agy conversations clean`, and docs (provider reference, operating contract, loss table, "not confirmed by Google").
5. **Default flip gates:**
   - macOS keychain and Linux file-token profiles pass
   - every auxiliary path (models, usage, spawn shorthand, completion refresh) routes safely, with no fallback
   - crash, cancel, timeout and branch-ownership tests pass
   - concurrent shared-store and process-cap tests pass
   - explicit `safe: false` behaves as before
   - unsupported surfaces are refused with clear errors

   Then switch the `nil` default to `true` and add a release note.

Tests use a fake ACP agent (a helper-process binary) driven by sanitized real
ACP traces per agy version (capture from `tmp/agysafe/*.log`), injectable timers,
and the `internal/testutil` engine harness. No network or real accounts.

## Losses versus `safe: false`

- Tool output above 9,000 bytes needs `read_spill` round trips.
- Prompts over about 150 KB are refused until phase 4, then need `read_spill`.
- Mismatch replays of long transcripts are truncated.
- Invisible Unicode and ESC are stripped from user text.
- The harness prompt (about 7 KB, cached), extra agy tools and notices cost tokens. agy's harness names the isolated launch directory as the workspace, corrected through `append`.
- No context window until the first `usage_update`.
- File-token platforms need a one-time `term-llm agy-login`, separate from any normal agy login.
- No shared-login proxy and no wire audit. An ACP-frame and bridge trace replaces wire audit for debugging.

## Decisions

- Q1 (shared-login proxy, wire audit): refused in safe mode with an error naming `safe: false`. An ACP-frame and MCP bridge trace is the debugging substitute.
- Q2 (serve compatibility endpoints, MCP sampling, benchmark): no changes. Safe mode adds no restrictions to these surfaces.
- Q3 (harness prompt): keep agy's harness (`excludeDefaultComponents: false`), with no option to strip it in safe mode.
