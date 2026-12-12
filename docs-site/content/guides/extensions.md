---
title: "Make UI Mine: web extensions"
description: "Personalize term-llm's web interface with local CSS and JavaScript, or ask the extension builder to build a look for you."
---

Web extensions are trusted local CSS and JavaScript loaded by `term-llm serve web`. A theme can be CSS-only; a utility can use JavaScript. Multiple extensions can run together, in the order you choose. No frontend rebuild is needed.

## Make UI Mine

Open **Settings → Extensions → Make UI Mine**. This opens a conversation with the built-in `extension-builder`, or resumes an existing extension builder session.

Try:

> Make this feel like a quiet reading room. Warm colors, compact navigation, and slightly softer borders. Keep code easy to read.

The extension builder can inspect the app's actual source, write extension files, update the enabled list in config, and reload extension discovery. Its `ui_activate_extensions` tool requests automatic browser activation after its changes; no manual activation step is needed. Connected HTTP browsers reload when responses finish, drafts/attachments are clear, and dialogs are closed. Safe-mode tabs never auto-activate. The verified built-in web agent automatically receives file-tool access only to the extension directory, not the main config, its parent, or shell commands. Custom agents and child agents do not inherit this capability.

Extensions affect the web process, not only the browser that enabled them. Other clients see changes when they reload. The settings panel shows whether the enabled list comes from config or boot flags.

## Install from GitHub

Any GitHub repository with an `extension.yaml` at its root, or in a subdirectory, can be installed:

```bash
term-llm extensions install term-llm/term-llm/examples/extensions/dracula
term-llm extensions install owner/repo@v1.2.0              # a branch, tag or commit
term-llm extensions install owner/repo/themes/dracula      # a subdirectory
term-llm extensions install https://github.com/owner/repo/tree/main/themes/dracula
term-llm extensions install owner/repo --name glow         # choose the extension ID
```

term-llm resolves the ref to an exact commit, downloads that commit's archive and shows the title, source, commit, file count and whether the extension contains JavaScript before asking to install. It does not run `git` or anything from the repository. Only the manifest, supported assets, and Markdown, text and license files are kept; links and hidden files are not. The same file-count and size limits as the extension scanner apply, and the files are validated before they are moved into place. The ID defaults to the subdirectory name, or the repository name without a `term-llm-` prefix.

Installed extensions start disabled. Enable them in Settings like any other extension. Install refuses an ID that the enabled list (`extensions.yaml`, or `serve.extensions` when that file does not exist) already names, so nothing turns on without you choosing it.

```bash
term-llm extensions                   # list extensions, their status and source
term-llm extensions update dracula    # show changed files, then ask to update
term-llm extensions update --all
term-llm extensions update dracula --ref v2.0.0
term-llm extensions rollback dracula  # restore the version the last update replaced
term-llm extensions remove dracula    # also removes it from the enabled list
```

Extensions never update on their own. An update lists the files it adds, changes and removes relative to the installed copy, and asks again before turning a CSS-only extension into one that runs JavaScript; `--yes` does not approve that, so unattended updates need `--allow-js` as well. The install record keeps a hash of every file, so an update also lists the files you or the extension builder edited, added or deleted since install. It asks again before replacing them, and unattended updates need `--overwrite-local`. Installs recorded before per-file hashes existed can only tell that something was edited, not which files. Files in the installed copy that are not extension files, such as local build output, are listed and left in the rollback copy. The replaced version is kept in `.previous/` for one rollback; running `rollback` again returns to the newer version. `install`, `update` and `remove` ask for confirmation; pass `--yes` to skip it, which is required without a terminal.

Install, update, rollback and remove take a lock on the extensions directory, as does saving the enabled list in Settings, so concurrent runs wait for each other. Each multi-step change is journaled; if one is interrupted, the next command (or a rescan in Settings) finishes it when its install record was written and undoes it otherwise. An update also stops if the installed files change between showing you the update and applying it.

Install records live in `extensions/extensions.lock.json`. Extensions you made yourself have no record, and `update` and `remove` refuse to touch them. Set `GITHUB_TOKEN` for private repositories and higher GitHub API rate limits; `GITHUB_API_URL` points at another API root, and the token is only sent to it over HTTPS or loopback. A running `term-llm serve web` picks up changes after **Rescan files** in Settings.

### Safety checks

Before every install and update, a static check reads the extension's JavaScript, CSS and SVG without running them and flags patterns such as network requests (`fetch`, `WebSocket`, `sendBeacon`), `eval`, remote or runtime-chosen imports, reading the web UI's sign-in token or browser storage, encoded strings, external URLs, minified code, remote CSS `url()` and scripts in SVG. Lines that are only comments are not checked for URLs, so bundled libraries' license headers don't flag. The check is a fixed set of patterns: text in the code cannot argue it out of a finding, but a determined author can write code it misses, and some findings are harmless. Findings are shown with their file, line and severity.

For an extension with JavaScript that isn't official, term-llm then offers an AI review. Official means a repository in the `term-llm` GitHub organization at a commit on that repository's default branch. GitHub serves commits from forks through the parent repository, so a commit from a pull request or fork is shown as an unverified publisher and treated like any other community extension. A repository that redirects (for example after moving out of the organization) is not official either:

```text
This extension contains JavaScript. Scan it before installing? [Y/n]
```

The review uses the built-in `extension-reviewer` agent's prompt and model preferences, and your default provider otherwise. It runs as a single model call with no tools: the extension's files are sent in the prompt as untrusted data, so nothing in them can make the reviewer run anything. It explains in plain words what the code does and lists concerns with a severity. Updates send added files, and diffs plus the full new text of changed files; when the manifest changes, its entry points are sent in full too. The static check on an update covers lines that are not already in the installed copy. Large extensions are reviewed in part, and the review says which files it skipped. Without a configured provider, only the static check runs; when you asked for the review with `--scan` or `--provider`, the command stops instead. Choosing a provider asks for the review the same way `--scan` does.

```bash
term-llm extensions install owner/repo --scan              # always review, even official or CSS-only
term-llm extensions install owner/repo --no-scan           # static check only
term-llm extensions install owner/repo --provider claude-bin:sonnet
```

With `--yes`, the AI review runs without asking. When either check reports a high-severity issue, the review is incomplete (files left out to fit its size limit could hold anything), or the review runs but fails (a reply it can't read counts, since extension code can cause one on purpose), the confirmation asks to proceed anyway and `--yes` alone does not approve it; pass `--accept-risk` as well. Extensions that call the term-llm API read the sign-in token and get a high-severity static finding, as do bundles that build code at runtime with `new Function`, so installing them unattended needs `--accept-risk`. Neither check is a guarantee. Only install code you trust.

## Directory and manifest

By default, extensions live in `$XDG_CONFIG_HOME/term-llm/extensions`, or `~/.config/term-llm/extensions` when XDG_CONFIG_HOME is unset:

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

Each immediate subdirectory is an extension. Its directory name is its ID: lowercase letters, numbers and hyphens, up to 64 characters, starting with a letter or number.

```yaml
title: My reading room
description: Warm paper, quiet borders, and a little more breathing room
format_version: 1
css: style.css
js: main.js
icons: icons.svg
```

At least one of `css`, `js` or `icons` is required. Entries, module imports, fonts and images use relative paths. Use browser-ready JavaScript modules, not TypeScript or JSX. Symlinks and paths outside the directory are not supported. Each extension may contain up to 512 supported assets; enabled assets share a 32 MiB snapshot budget.

Example theme and clock directories are available in the repository under `examples/extensions/`.

## Network permissions

The web UI sends a Content-Security-Policy (see [Content-Security-Policy](#content-security-policy)). By default the page may only load scripts, styles, fonts and images from its own origin and talk to its own server. An extension that fetches from an API, shows remote images, or loads web fonts or remote stylesheets declares those origins in `extension.yaml`:

```yaml
permissions:
  connect: [https://api.example.com, wss://stream.example.com]  # fetch, XHR, EventSource, WebSocket
  img: [https://images.example.com, https://*.cdn.example.com]   # <img>, CSS backgrounds
  font: [https://fonts.gstatic.com]                              # @font-face
  style: [https://fonts.googleapis.com]                          # <link rel=stylesheet>, @import
```

The `font` and `style` pair above is what Google Fonts needs: the stylesheet comes from `fonts.googleapis.com` and the font files from `fonts.gstatic.com`.

Each entry must be a bare origin:

- `https://host` or `https://host:port`. IPv4 literals such as `https://203.0.113.9` are accepted; IPv6 literals are not.
- `https://*.example.com` covers subdomains of `example.com` (not `example.com` itself). The part after `*.` must be a registrable domain, not a public suffix: `*.co.uk`, `*.workers.dev`, `*.vercel.app` and `*.ngrok.io` are rejected because they would cover every tenant of a shared hosting domain. Name your own subdomain instead, such as `https://*.my-app.workers.dev`.
- `http://` (and `ws://` for `connect`) only for `localhost` and `127.0.0.1`, for local development.
- `wss://` origins only under `connect`.
- No paths, queries, credentials, bare `*`, `data:` or other schemes. At most 16 origins per kind. Unknown kinds such as `image:` are errors.

An invalid `permissions` block makes the extension fail to load with a manifest error, like any other manifest problem. Only **enabled** extensions add origins to the policy, and editing `permissions` produces a new extension generation, so activation reloads open pages with the new policy.

**The policy is page-wide.** A browser applies one policy to the whole document, so an origin declared by one enabled extension is reachable by every extension and by the app itself. Review declared hosts as a property of your whole extension set. Settings → Extensions lists each extension's declared hosts.

Declared hosts are also included in the policy header of pages served before sign-in. A bearer-token page starts extensions as soon as the token is accepted, without reloading, so the policy must already allow their hosts. Anyone who can load the sign-in page can therefore see the list of declared origins (not the extensions' code or settings).


## Speed badge colors

Fast and Ultrafast are black in the light theme and use light text on a near-black background in the dark theme. To give the tiers different colors, set these variables in your extension stylesheet:

```css
:root {
  --speed-fast-color: var(--accent-blue);
  --speed-ultrafast-color: var(--accent-amber);
}
```

The variables set the text color in the header badges and the selected speed option, as well as the knob color on the Fast-only switch. You can also set `--speed-fast-bg` and `--speed-ultrafast-bg` to change the badge and selected backgrounds. Unset variables keep the default colors.

## Icons

The web UI draws its line icons from an SVG sprite. An extension can replace any of them with `icons:`, an SVG file holding one `<symbol>` per icon it replaces, with the icon's name as its `id`:

```xml
<svg xmlns="http://www.w3.org/2000/svg">
  <symbol id="send" viewBox="0 0 24 24"><path d="M5 12h14"/><path d="m13 6 6 6-6 6"/></symbol>
  <symbol id="copy" viewBox="0 0 24 24"><rect x="8" y="8" width="12" height="12" rx="2"/></symbol>
</svg>
```

Icons you don't list keep the built-in drawing. Every icon in the page carries its name in a `data-icon` attribute, so inspecting one shows what to call its symbol; the full set is `frontend/src/components/icons.svg` in the source, which the extension builder can read. Unknown names are ignored. When several enabled extensions replace the same icon, the later one in the enabled list wins.

Symbols are drawn in the current text colour and inherit `fill="none"`, `stroke="currentColor"`, round line caps and the stroke width, so 24×24 line icons such as Lucide's need no attributes of their own. For a filled icon, set `fill="currentColor" stroke="none"` on its shapes. Any `viewBox` works. Symbol ids use lowercase letters, numbers and hyphens, and a sprite may be up to 1 MiB.

To change only the weight of every line icon, set `--icon-stroke-width` in your stylesheet (the default is `1.9`):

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

`serve.extensions_dir` overrides the default directory. For the enabled list, explicit flags override `extensions.yaml`, which overrides legacy `serve.extensions` in the main config (used only when the local file is absent). An explicitly empty list disables all extensions. `--disable-extensions` is a process-wide kill switch that cannot be overridden through the web UI.

In Settings, check the extensions you want, reorder them with the arrows, and select **Save and reload UI**. **Disable all** clears the selection; save to persist it. Saves update only `extensions.yaml`, preserving comments; the main config is never rewritten. If another client changed config, refresh the list before saving again.

After editing files/config manually, use **Rescan files**, then refresh the browser. The extension builder's `ui_extensions` tool can also rescan without reloading browsers. Its separate `ui_activate_extensions` tool rescans and requests automatic activation; it reports a request, not confirmation of rendering. Boot overrides remain authoritative after a rescan.

## Loading and updates

The server validates and snapshots enabled assets on startup or explicit rescan. A running page never reads half-written files directly. CSS is loaded in enabled-list order, followed by each extension's JavaScript activation. Later CSS obeys the normal cascade.

For signed-in page loads, the server links enabled stylesheets in the page's `<head>`, so themes apply from the first paint instead of after the app starts. JavaScript still activates after startup, so styles that depend on attributes or classes your script sets appear once it runs. Put the default look in plain CSS rules so the first paint is already correct.

The browser uses generation-scoped URLs, and extension assets are excluded from the service-worker shell cache. A browser can keep the assets in its private HTTP cache, but must check with the server before reusing them. If the request is still authorized and the generation is current, the server can confirm the cached copy without sending the asset again. After a rescan, requests for an old generation receive a reload-needed response. A full page reload resets JavaScript effects; there is no hot-uninstall or mandatory publication/revision system.

Direct HTTP and Hub-proxied HTTP connections are supported.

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

The host provides:

- `root`: the Preact application root.
- `mount`: a dedicated element outside Preact ownership for your extension.
- `getContext()`: the current session ID, frontend asset version and app prefix.
- `onSessionChanged(callback)`: subscribes immediately and on changes; returns an unsubscribe function.
- `getContextUsage()`: the active session's latest approximate context snapshot, or `null`. The snapshot contains `usedTokens`, optional `inputLimit`, cumulative `cachedInputTokens`, `estimated`, and optional `autoCompactAt`: the occupancy at which term-llm itself compacts, absent when it does not (for example with providers that manage their own context).
- `onContextUsageChanged(callback)`: delivers that snapshot immediately and after session loads, changes, or completed responses; returns an unsubscribe function.
- `insertComposerText(text)`: appends draft text without submitting it.
- `icon(name)`: returns a new `<svg>` element drawing the named icon as the app does, including any extension's replacement, for use in your own controls.

Context usage deliberately differs from aggregate response usage: `usedTokens` approximates current context occupancy, while `cachedInputTokens` is cumulative session accounting. Keep an approximation marker such as `~`, and omit percentages when `inputLimit` is unavailable.

Direct DOM access is allowed, but prefer CSS and dedicated mounts to moving Preact-owned nodes. Private selectors may change between releases. Canvas-rendered terminal content does not automatically restyle when CSS changes.

### Sidebar session metadata

Rendered sidebar chat rows expose read-only session metadata for extensions:

- `data-session-id`: the row's session ID, including ordinary, pinned, project and search-result rows. Use this instead of matching titles, which need not be unique.
- `data-session-agent`: the session's recorded `agent` value, omitted when no agent is recorded. Do not infer a default from the new-chat picker or model. This is session-level metadata, not a history of agents or delegated subagents used for every turn.

Unsent draft rows do not expose these attributes. Extensions can feature-detect the attributes and observe row changes without fetching transcripts or inspecting Preact internals. Treat attribute values as text, not HTML, and do not modify these host-owned attributes.

These values are already present in the authorized browser's session data; the attributes add no new API or permissions. They apply to the chat sidebar, not public share/export pages. Agent names remain visible to trusted page scripts and should not contain secrets.

## Recovery

Open the current web URL with **`?safe-mode=1`**, preferably in a fresh tab if JavaScript has frozen the original page. Safe mode skips all extension CSS and JS. It stays on for that tab until you explicitly exit it, including across session navigation.

The stock settings panel remains available for repair or disabling extensions. Saving configuration does not exit safe mode automatically. To disable extensions for the whole process, restart with `--disable-extensions` or remove the enabled list from config.

**Extensions are trusted application code, not sandboxed widgets.** They can read displayed conversations and act with the browser's authenticated access. Safe mode recovers UI breakage; it does not undo network requests, data disclosure or malicious persistent changes. Only enable code you trust. The [Content-Security-Policy](#content-security-policy) limits which hosts the page can contact; it does not isolate extensions from the app or from each other.

## Content-Security-Policy

`term-llm serve web` attaches a Content-Security-Policy to the web UI page. It limits where page scripts (including extensions and any injected script) can send data or load resources from:

```text
default-src 'self'; script-src 'self' blob: 'sha256-…'; style-src 'self' 'unsafe-inline' <style origins>;
img-src 'self' data: blob: <img origins>; font-src 'self' data: <font origins>;
connect-src 'self' <connect origins>; media-src 'self' data: blob:; worker-src 'self';
frame-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'self';
form-action 'self'; frame-ancestors 'self'; report-uri <base>/v1/csp-report
```

Inline bootstrap scripts are allowed by hash, not with `'unsafe-inline'`. `blob:` in `script-src` exists only for the live-voice audio worklet, which the page builds from a `blob:` URL; it lets page script run code it constructed itself, which an attacker who can already run script gains little from. Styles keep `'unsafe-inline'` because the startup screen, math and code highlighting use inline styles. Same-origin WebSockets and server-sent events are covered by `'self'`.

External images and media in model replies (`![](https://…)`) are **not** allowed by default. Loading a remote image is the usual way a prompt-injected reply leaks conversation data, so the policy reports it (and blocks it when enforced). The same applies to remote `image_url` inputs sent by API clients and shown in the transcript. The stock UI loads no other remote images: its icons are bundled and uploads, generated images and media are served by term-llm. To allow a trusted image host, declare it in an extension's `img` permission.

Set the mode with `serve.csp` in `config.yaml` or `--csp`:

| Mode | Behaviour |
| --- | --- |
| `report-only` (default) | Sends the policy as `Content-Security-Policy-Report-Only`. Nothing new is blocked; the browser reports what would have been. |
| `enforce` | Sends the policy as `Content-Security-Policy`. Undeclared requests are blocked. |
| `off` | Sends no page policy. |

In every mode `frame-src 'self'` stays enforced, so chat HTML previews cannot frame other sites.

Browsers post violation reports to `<base>/v1/csp-report`. Reports carry no custom auth header, so this one endpoint accepts unauthenticated POSTs. It accepts only reports about a page on the request's own host below the base path (a reverse proxy in front of term-llm must preserve the `Host` header), limits bodies to 16 KiB, and rate limits each client address with a small global cap on top. Client addresses honour `X-Forwarded-For` only from `--passkey-trusted-proxy` peers. Only the directive, the blocked origin and the source file path are kept, in a small in-memory list; document URLs, query strings and code samples are discarded, and report bodies are never logged. A request from a script under `extensions/<generation>/<id>/` is attributed to that extension, and Settings → Extensions shows its recent "would be blocked" (or "blocked") requests. Because the endpoint is unauthenticated, treat these warnings as hints: someone who can reach the server could post fake ones.

Through a Hub, the Hub rewrites the node's `report-uri` onto the node mount and adds hashes for the scripts it creates or rewrites. Reports then pass through the Hub's own authentication (browsers that send reports without the Hub session cookie drop them), and the node also accepts reports about the Hub's public host and node mount.

**Upgrade the Hub before switching nodes to `enforce`.** An older Hub rewrites the node's UI-prefix script and injects its own context script without adding their hashes. An enforcing node opened through it then blocks both, and open-via-hub breaks. Report-only nodes keep working through an older Hub, although their reports are not delivered because it does not rebase `report-uri`.

A suggested rollout is to leave the default `report-only` running with your usual extensions, check Settings → Extensions for warnings, add any missing `permissions`, then switch to `serve.csp: enforce`.

## Source inspection and cache

The specialist has two opt-in tools:

- `ui_extensions`: current directory/config/flag provenance and reload, plus browser-loaded context when available.
- `ui_get_source`: list, bounded read, or approved extraction of stock readable source; `target: compiled` exposes the exact shipped HTML/CSS/JS. Installed extension files are inspected with the ordinary file tools using paths from status.

New release builds privately embed a compressed readable-source archive. It is extracted/read only on demand, not sent to ordinary browser sessions or dumped wholesale into model context. Source inspection never includes rendered HTML with injected credentials.

When exact readable source is unavailable, the resolver tries published source: most recent stable release for development builds, or the closest suitable release at/below the running version. Failing that, it returns compiled/minified assets. Provenance and mismatches are explicit; older source is guidance, not an exact representation of the running UI.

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

This builds the app, creates an isolated home/config/workspace with no user credentials, installs Dracula plus a JavaScript clock, exercises enabling and settings, deliberately breaks the theme, and repairs it through safe mode. It runs desktop/mobile Chromium tests and retains screenshots under `.cache/extensions-smoke/`. It uses the debug provider for infrastructure testing, not a live-model design evaluation.
