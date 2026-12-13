---
title: "Make UI Mine: web extensions"
description: "Personalize term-llm's web interface with local CSS and JavaScript, or ask the extension builder to build a look for you."
---

`term-llm serve web` loads trusted extensions in order without rebuilding. Use CSS for themes, JavaScript for controls and optional server-side SQLite for shared data.

## Make UI Mine

**Settings → Extensions → Make UI Mine** starts or resumes `extension-builder`.

Try:

> Make this feel like a quiet reading room. Warm colors, compact navigation, and slightly softer borders. Keep code easy to read.

The builder can inspect source, edit extensions and request activation with `ui_activate_extensions`. HTTP browsers reload when responses finish, drafts and attachments are clear and dialogs are closed. Safe-mode tabs never auto-activate. Only the verified built-in web builder gets automatic file-tool access to the extension directory, not parent directories, main config or shell. It cannot approve SQL. Extensions apply across browsers on this server.

## Install from GitHub

Install a repository or subdirectory containing `extension.yaml`:

```bash
term-llm extensions install term-llm/term-llm/examples/extensions/dracula
term-llm extensions install owner/repo@v1.2.0              # a branch, tag or commit
term-llm extensions install owner/repo/themes/dracula      # a subdirectory
term-llm extensions install https://github.com/owner/repo/tree/main/themes/dracula
term-llm extensions install owner/repo --name glow         # choose the extension ID
```

Review the commit, source, files and size before confirming. Installation runs neither code nor `git`. Only manifests, supported assets, database SQL, Markdown, text and licenses survive; hidden files and links are excluded. IDs default to directory or repository names minus `term-llm-`. Enabled IDs (including legacy defaults) are rejected. Enable in Settings.

```bash
term-llm extensions                   # list extensions, their status and source
term-llm extensions update dracula    # show changed files, then ask to update
term-llm extensions update --all
term-llm extensions update dracula --ref v2.0.0
term-llm extensions rollback dracula  # restore the version the last update replaced
term-llm extensions remove dracula    # also removes it from the enabled list
```

Updates are manual. Check the file diff and local edits before confirming. `--yes` skips ordinary prompts and is required without a terminal. Unattended updates also need `--allow-js` to add JavaScript, `--overwrite-local` to replace local edits, and `--allow-db` for database extensions (also on install). `.previous/` keeps one rollback copy, including dropped files. Rollback swaps code, **not data**.

Install, update, rollback, remove and Settings saves share a directory lock. Interrupted changes recover on the next command or rescan, finishing recorded installs and undoing others. Updates stop if files change during review. `extensions/extensions.lock.json` records source and file hashes; older records may only detect edits, not identify them. Local extensions aren't tracked, updated or removed by the installer.

Use `GITHUB_TOKEN` for private repositories or higher limits. `GITHUB_API_URL` overrides the API root; tokens require HTTPS or loopback. After CLI changes select **Rescan files** in Settings, then reload.

### Safety checks

A static scan reports file, line and severity for patterns including network calls, token access, session creation, dynamic code, external assets and server file operations. It never runs the code. False positives and missed findings are possible.

Community JavaScript and SQL also prompt for AI review. Only default-branch commits in non-redirected `term-llm` GitHub repositories count as official, not fork commits accessible through the parent repository.

The built-in `extension-reviewer` makes one tool-free model call using its provider preferences or your default. Files go to the provider as untrusted data. Updates review changed files, including diffs, entry points when the manifest changes, and the whole SQL program. Oversized reviews list omissions; SQL must fit in full. Without a provider only static checks run, unless you explicitly requested AI review, which then fails.

```bash
term-llm extensions install owner/repo --scan              # always review, even official or CSS-only
term-llm extensions install owner/repo --no-scan           # static check only
term-llm extensions install owner/repo --provider claude-bin:sonnet
```

`--yes` accepts the default AI review. High-severity findings (including sign-in token access and runtime code generation), failed or incomplete reviews require additional confirmation or `--accept-risk`. Neither check guarantees safety.

## Directory and manifest

Default: `$XDG_CONFIG_HOME/term-llm/extensions` (normally `~/.config/term-llm/extensions`).

```text
extensions/
  extensions.yaml       # ordered enabled list
  extensions.lock.json  # where installed extensions came from
  dracula/
    extension.yaml
    style.css
  studio-clock/
    extension.yaml
    style.css
    main.js
```

Each direct subdirectory names an extension: 1–64 lowercase letters, digits or hyphens; no leading hyphen.

```yaml
title: My reading room
description: Warm paper, quiet borders, and a little more breathing room
format_version: 1
css: style.css
js: main.js
icons: icons.svg
```

Specify `css`, `js` or `icons`. Use browser-ready modules, not TypeScript or JSX. Keep entries, imports, fonts and images relative and inside the directory; no symlinks. Limit: 512 supported assets per extension, 32 MiB total enabled. Examples: `examples/extensions/`.

## Speed badge colors

Fast and Ultrafast use black text in light mode and light text on near-black in dark mode. To distinguish them:

```css
:root {
  --speed-fast-color: var(--accent-blue);
  --speed-ultrafast-color: var(--accent-amber);
}
```

These colors apply to badge text, selected options and the Fast-only knob. Set `--speed-fast-bg` and `--speed-ultrafast-bg` for badge and selection backgrounds. Omit variables to keep defaults.

## Icons

Set `icons:` to an SVG sprite with one `<symbol>` per replacement. Its `id` is the icon name:

```xml
<svg xmlns="http://www.w3.org/2000/svg">
  <symbol id="send" viewBox="0 0 24 24"><path d="M5 12h14"/><path d="m13 6 6 6-6 6"/></symbol>
  <symbol id="copy" viewBox="0 0 24 24"><rect x="8" y="8" width="12" height="12" rx="2"/></symbol>
</svg>
```

Inspect `data-icon` for names or see `frontend/src/components/icons.svg`. Unknown symbols are ignored; unspecified icons keep their defaults and later extensions win conflicts. IDs use lowercase letters, numbers and hyphens. Sprites support any `viewBox` up to 1 MiB per file.

Symbols inherit `fill="none"`, `stroke="currentColor"`, round caps and stroke width. Use `fill="currentColor" stroke="none"` for filled shapes.

Set line weight with `--icon-stroke-width` (default `1.9`):

```css
:root {
  --icon-stroke-width: 1.5;
}
```

Replaced icons apply from the first paint, like stylesheets, and safe mode skips them.

## Enable extensions

Add an ordered list to `extensions/extensions.yaml`:

```yaml
enabled:
  - dracula
  - studio-clock
```

Or use boot flags:

```sh
term-llm serve web --extensions dracula,studio-clock
term-llm serve web --extensions-dir ./extensions --extensions dracula
term-llm serve web --extensions ''
term-llm serve web --disable-extensions
```

`serve.extensions_dir` changes the directory. Enabled list precedence: flags, `extensions.yaml`, then legacy `serve.extensions` if the file is absent. An empty list disables everything. The UI cannot override `--disable-extensions`.

In Settings, select and reorder extensions, then **Save and reload UI**. **Disable all** also requires saving. Only `extensions.yaml` changes; comments survive. Refresh before saving if another client changed configuration.

After edits, **Rescan files** and refresh. `ui_extensions` rescans; `ui_activate_extensions` also requests activation without confirming rendering. Boot flags still apply.

## Loading and updates

Startup and rescans snapshot validated assets. CSS loads in order in `<head>` before signed-in first paint; JavaScript activates in order after startup.

Direct and Hub URLs include the generation and bypass the service-worker cache. Private caches revalidate unchanged assets without retransmission. Reload to reset stale JavaScript effects.

## JavaScript helpers

An extension may export `activate(ui)`:

```js
export function activate(ui) {
  const label = document.createElement('span');
  label.textContent = 'My workspace';
  ui.mount.append(label);

  ui.onSessionChanged((sessionId) => {
    label.title = sessionId || 'New conversation';
  });

  ui.onContextUsageChanged((usage) => {
    if (!usage) {
      label.textContent = '';
      return;
    }
    const limit = usage.inputLimit ? `/${usage.inputLimit}` : '';
    label.textContent = `~${usage.usedTokens}${limit}`;
  });
}
```

- `root`: Preact root. Prefer CSS and `mount`; private selectors change. CSS can't restyle terminal canvas contents.
- `getContext()`: `sessionId`, frontend `version` and app `prefix`.
- `getContextUsage()`: current snapshot or `null`. Show estimates as `~`. `usedTokens` measures occupancy; `cachedInputTokens` is cumulative. Percentages require `inputLimit`. Only term-llm-managed compaction exposes `autoCompactAt`.
- `onSessionChanged(callback)` and `onContextUsageChanged(callback)` return unsubscribe. Both fire immediately and on changes; usage also fires on loads and completed responses.
- `insertComposerText(text)`: append without sending.
- `icon(name)`: new `<svg>` including replacements.

### Project sidebar and sessions

`ui.projects.mount(render)` adds a slot (`data-extension-slot` = extension ID) above chats in each expanded, available, unarchived project. Return cleanup synchronously for collapse/removal. `mount` returns unregister.

```js
export function activate(ui) {
  if (!ui.projects || !ui.agents.list().includes('reviewer')) return;
  ui.projects.mount(({ element, projectId }) => {
    const button = document.createElement('button');
    button.textContent = 'New review chat';
    button.onclick = async () => {
      button.disabled = true;
      try {
        const id = await ui.sessions.create({ projectId, agent: 'reviewer' });
        if (button.isConnected) await ui.sessions.open(id);
      } catch (error) {
        button.textContent = String(error);
      } finally {
        button.disabled = false;
      }
    };
    element.append(button);
  });
}
```

`agents.list()` returns selectable names (none when pinned). `sessions.create` saves a blank chat without navigation, sends or draft changes. Omit `projectId` outside projects. Create on request; save the ID. Never auto-retry.

`sessions.open(id)` navigates even to unloaded chats, returning `opened`, `missing` or `superseded`. It can close the shell or interrupt connecting voice before lookup finishes. Both helpers can reject. Keep bookmarks on errors or supersession.

### Ongoing conversations

```js
function followBookmark(ui, id) {
  ui.sessions.setContextPolicy?.(id, { idleHours: 5, retainTurns: 2, retainTokens: 2000 });
  return () => ui.sessions.setContextPolicy?.(id, null);
}
```

Register on activation; call the returned function on removal. Registration is synchronous and tab-local. Last enabled extension wins; `null` clears yours. Required integers: hours 1–168, turns 0–10, estimated tokens 0–8000. Invalid values throw. Either zero retention limit omits prior text.

Here the next eligible Web composer send after five idle hours carries at most two exchanges as historical quotes. The context change persists; scrollback stays intact. No summarizer runs. Requires an owner, a completed chat and host-managed context. Opening, steering and recovery never trigger it.

`ui.sessions.watchTitle(id, callback)` returns unsubscribe. It reports `{id, title, agent, projectId, responseId}` immediately and on changes, or `null` outside the loaded catalog. Independently:

```js
if (snapshot?.responseId) {
  await ui.sessions.refreshTitle(snapshot, { lookbackHours: 5, maxTurns: 10, minNewTurns: 2 });
}
```

Owners only. Returns whether saved. With `serve.auto_title`, refresh uses `maxTurns` exchanges after `minNewTurns` prompts (each 1–20, default 2). Optional `lookbackHours` (1–168) excludes older context and permits one exchange after that much inactivity. Manual names stick.

### Agent files

**Trusted JavaScript can change real agents, including executable scripts.** Uninstalling the extension doesn't undo edits.

```js
// Inside a click handler:
const a = ui.agents;
await a.create('ada', {
  'agent.yaml': 'name: ada\ntools:\n  enabled: [glob]\n',
  'system.md': 'You are Ada. {{file:prompts/voice.md}}',
  'prompts/voice.md': 'Be concise.'
});
const id = await ui.sessions.create({ agent: 'ada' });
await ui.sessions.open(id);

// Later, edit one fragment:
const path = 'prompts/voice.md';
const file = await a.read('ada', path);
await a.update('ada', { [path]: 'Give one example.' }, {
  ifMatch: { [path]: file.revision }
});
```

Await `a.catalog()` for registry summaries, `a.files(name, dir?)` for one directory and `a.read(name, path)` for raw `{content, revision, executable}` (strict UTF-8; specify `{encoding: 'bytes'}` for binary).

Map relative paths to strings, `Uint8Array` or `{content, executable}`. Omit unchanged files; `null` deletes. `ifMatch` checks revisions (`null` requires absence). Reload on conflict. Never retry uncertain saves automatically.

Saves return `{name, revisions}` and take effect next chat turn. Only owners can edit user agents. `create` can shadow read-only built-ins and search paths. No symlinks. Saves validate `agent.yaml` but aren't crash-atomic. Replacements and deletions require hard links.

### Native memory fragments

`ui.memory` uses the server's configured `memory.db`, scoped to one agent across projects. Only owners can use it, not linked devices. No extension database grant is needed.

```js
const agent = 'ada';
const { items, nextCursor } = await ui.memory.list({ agent, prefix: 'fragments/' });
const matches = await ui.memory.search({ agent, query: 'retry policy' });
const key = { agent, path: 'fragments/projects/retries.md' };
const note = await ui.memory.read(key);
if (note.sources[0]) await ui.sessions.open(note.sources[0].sessionId);
// On Save, using the revision captured when editing started:
if (note.editable) await ui.memory.update({ ...key, content: draft, ifMatch: note.revision });
```

Pass `nextCursor` back as `cursor`. Lists contain metadata, not bodies. Lists and searches default to 25 results, up to 100. Search returns bounded plain-text excerpts and scores from local full-text search; it skips protected bodies. Browsing doesn't initialize or migrate stores, bump access counts, or call models; missing or incompatible stores return `unavailable`.

`create({agent, path, content})` can initialize a store and returns `{path, revision}`. Updates return the new revision. On conflict (409), retain drafts and reload; never retry blindly.

After confirming deletion with the user, `await ui.memory.delete({...key, ifMatch: note.revision})` removes one fragment, including its index entries, embeddings and source links. It returns `{path}`. This doesn't erase source conversations or regenerate `recent.md`.

Writes accept up to 8,192 UTF-8 bytes. Excluded paths stay hidden; redacted, incomplete and oversized fragments can't be edited or deleted. `contentOmitted` means no safe complete body could be returned. The 20 newest recorded sources (`sourcesTruncated` signals omissions) describe origin, not version history. Message ranges are half-open, not UI anchors. Some source chats may be unavailable. Treat returned text as untrusted.

### Sidebar session metadata

Ordinary, pinned, project and search rows expose `data-session-id` and, when known, `data-session-agent` (recorded agent, not delegate or default). Drafts expose neither. Treat values as text, never HTML. Keep secrets out of names.

### Jobs inspector

`ui.jobs.list({limit?, offset?})` and `runs({jobId?, limit?, offset?})` return `{items, total}`. Pages default to 50, maximum 200. Use `read(jobId)` for a schedule and `run(runId)` for one attempt:

```js
const { items } = await ui.jobs.runs({ jobId, limit: 10 });
const failed = items.find(run => run.status === 'failed');
if (failed) showFailure(await ui.jobs.run(failed.id));
```

A schedule includes `runnerType`, `triggerType`, the configured `agent` (if any), `timezone` and `lastRun` when available. A paused schedule omits `nextRunAt`. `runs()` without `jobId` spans all jobs. Use `ui.sessions.open(run.sessionId)` only when `sessionId` is present.

Only `run()` includes `response`, `stdout`, `stderr`, and `error`, each capped at 64 KiB. Render this sensitive output as text. `outputTruncated` and `outputUnavailable` describe the preview, not execution (`truncated`). Refresh open running attempts only. Missing records return 404; unavailable sources return 503. Only local runs can link to chats.

Trusted Web owners only, not linked devices. Co-hosted jobs already expose authenticated scheduler controls; this API is read-only, not a sandbox. On split hosts, configuring `TERM_LLM_JOBS_SERVER` and server-side `TERM_LLM_JOBS_TOKEN` grants owners read access to **all** jobs there. Use the exact API base, including any mount prefix. On older jobs servers, large records may exceed the read budget; upgrade the scheduler for bounded previews.

## Server-side SQLite

For a searchable prompt collection, add `database: true` to a JavaScript manifest. Create `database/migrations/001_prompts.sql`:

```sql
CREATE VIRTUAL TABLE prompts USING fts5(body);
```

In `database/queries.sql`, name each operation:

```sql
-- name: recent :many
SELECT rowid, body FROM prompts ORDER BY rowid DESC LIMIT 10;

-- name: search :many
SELECT rowid, body FROM prompts WHERE prompts MATCH :q ORDER BY rank, rowid LIMIT 20;

-- name: save :exec
INSERT INTO prompts(body) VALUES(:body);
```

Inside `activate(ui)`, call by name, never with SQL:

```js
const stop = ui.db.watch('recent', {}, ({ rows }) => render(rows), console.error);
// In a click handler:
await ui.db.execute('save', { body: 'Check Postgres plans' });
const { rows, truncated } = await ui.db.query('search', { q: 'postgres' });
// Call stop() on teardown.
```

- `:many` reads one query; `:one` additionally rejects multiple rows. Both return `{rows, truncated}`. Use distinct column names. Page in SQL with a deterministic order. Results stop at 500 rows or 1 MiB of row JSON; oversized first rows fail. Large integers return as strings; BLOB results aren't supported.
- `:exec` commits up to 32 writes together, returning `{changes}`. Never retry uncertain writes automatically. Bind exactly the named JSON scalars (64 parameters, 256 KiB request). Use strings outside JavaScript's safe integer range.
- `watch` returns an unsubscribe function. Within one activation, identical watches share a read and an immutable result. The first read runs immediately. Commits, including from other browsers, trigger refreshes in 100 ms windows. No polling. Reconnecting checks the revision before rereading. Reload stale tabs after extension changes.

By default every commit refreshes every watch for this extension. To narrow updates, put matching `-- scope:` lines directly below the operation headers:

```sql
-- name: roster :many
-- scope: rosters :project
SELECT agent, avatar FROM roster WHERE project=:project ORDER BY agent;

-- name: avatar :exec
-- scope: rosters :project
UPDATE roster SET avatar=:avatar WHERE project=:project AND agent=:agent;
```

Use consistent text or integer IDs. `-- scope: rosters` covers all projects in that group. An unscoped operation on either side matches everything. Scopes are promises, not inferred dependencies: include trigger effects and leave cross-group operations unscoped. Missed revisions force a full refresh.

**SQL runs on the server.** Review before approving. For local or edited SQL, run `term-llm extensions approve-db <id>` interactively, then rescan. Approval binds the directory, ID and SQL content. SQL isn't served as an asset. All authenticated clients can call enabled operations. Restrictions on functions, schema changes and attached databases aren't a sandbox.

Keep SQL under 64 KiB. Number immutable migrations consecutively (`001_name.sql`, `002_name.sql`). First use applies pending migrations and validates operations in one transaction. Migrations run without foreign-key cascades so table rebuilds preserve children. The host checks foreign keys before committing; normal writes enforce them. Changed history and older code targeting a newer schema fail closed. Check Settings and rescan after fixing errors. Operations have a two-second deadline; initialization gets ten.

One server owns each database under `$XDG_DATA_HOME/term-llm/extension-data/<store>/ext-<id>.sqlite3` (default data home `~/.local/share`). Data is shared per session store and ID, survives uninstall, and counts toward a 16,384-page limit. Reusing an ID reuses its data. Upgrades save one `.previous` backup. To reset or restore, stop the server, move the database and sidecars aside and optionally copy a matching backup into place. Restoring loses later edits.

## Recovery

Open the current web URL with **`?safe-mode=1`**, preferably in a fresh tab if JavaScript has frozen the original page. Safe mode skips all extension CSS and JS. It stays on for that tab until you explicitly exit it, including across session navigation.

The stock settings panel remains available for repair or disabling extensions. Saving configuration does not exit safe mode automatically. To disable extensions for the whole process, restart with `--disable-extensions` or remove the enabled list from config.

**Extensions are trusted application code, not sandboxed widgets.** They can read displayed conversations and act with the browser's authenticated access. Safe mode recovers UI breakage; it does not undo network requests, data disclosure or malicious persistent changes. Only enable code you trust.

## Source inspection and cache

The specialist has two opt-in tools:

- `ui_extensions`: current directory/config/flag provenance and reload, plus browser-loaded context when available.
- `ui_get_source`: list, bounded read, or approved extraction of stock readable source; `target: compiled` exposes the exact shipped HTML/CSS/JS. Installed extension files are inspected with the ordinary file tools using paths from status.

Releases embed a compressed readable-source archive, extracted on demand, never sent to ordinary browsers or dumped wholesale into model context. Inspection excludes HTML with injected credentials.

Otherwise, the resolver tries published source (latest stable for development builds, nearest suitable release at/below the running version otherwise), then compiled assets. Check provenance: older source may differ.

New releases publish:

```text
https://github.com/term-llm/term-llm/releases/download/vX.Y.Z/term-llm-ui-source.tar.gz
https://github.com/term-llm/term-llm/releases/download/vX.Y.Z/checksums.txt
```

Downloads are checksum-verified and cached under `$XDG_CACHE_HOME/term-llm/ui-source/` (default `~/.cache/term-llm/ui-source/`). Release metadata has a 24-hour freshness window; verified archives are content-addressed beneath `releases/<tag>/<sha256>/`. References are decompressed lazily in memory; explicit tool extraction writes a new approved workspace directory. Deleting the cache is safe. Offline/rate-limited requests use cached or compiled references. Older releases without the new artifact are skipped.

## Clean-room smoke test

From a source checkout:

```sh
bash scripts/extensions_smoke.sh
```

This builds the app and tests Dracula, a JavaScript clock, Settings, agent editing and safe-mode repair in an isolated workspace without user credentials. Desktop/mobile Chromium screenshots go under `.cache/extensions-smoke/`. Runs use the debug provider, not a live model.
