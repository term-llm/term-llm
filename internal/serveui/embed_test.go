package serveui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"io"
	pathpkg "path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGeneratedBundleAssets(t *testing.T) {
	for _, name := range []string{
		"dist/app.js", "dist/app.css", "dist/hub.js", "dist/hub.css", "dist/proxy.js", "dist/proxy.css", "dist/chunks/vendor.js",
		"dist/chunks/rich-highlight.js", "dist/chunks/rich-katex.js",
		"dist/chunks/highlight.js", "dist/chunks/highlight-cpp.js", "dist/chunks/highlight-terraform.js", "dist/chunks/highlight-blood.js", "dist/chunks/katex.js", "dist/chunks/katex.css", "dist/chunks/mcp-operations.js",
		"dist/chunks/MarkdownFilePreview.js", "dist/chunks/markdown-preview-store.js",
		"dist/chunks/ShellOverlay.js", "dist/chunks/markdown-document.js", "dist/chunks/file-text.js",
		"dist/assets/MarkdownFilePreview.css", "dist/assets/ShellOverlay.css", "dist/assets/ghostty-vt.wasm",
	} {
		body, err := testBuildAsset(name)
		if err != nil {
			t.Fatalf("testBuildAsset(%q): %v", name, err)
		}
		if len(body) == 0 {
			t.Fatalf("testBuildAsset(%q) is empty", name)
		}
	}
	if _, err := testBuildAsset("dist/app.js.map"); err == nil {
		t.Fatal("production source map must not be embedded")
	}
	if _, err := testBuildAsset("dist/hub.js.map"); err == nil {
		t.Fatal("Hub production source map must not be embedded")
	}
}

func TestGeneratedImportsPreloadsAndCSSURLsResolveToEmbeddedAssets(t *testing.T) {
	assetReference := regexp.MustCompile(`(?:["']|url\()((?:\.\.?/)[^"'()]+\.(?:js|css|woff2|png|svg))["') ]`)
	for _, name := range logicalPaths("static/dist") {
		if !strings.HasSuffix(name, ".js") && !strings.HasSuffix(name, ".css") {
			continue
		}
		assetName := strings.TrimPrefix(name, "static/")
		body, err := StaticAsset(assetName)
		must.NoErr(t, err)
		for _, match := range assetReference.FindAllSubmatch(body, -1) {
			resolved := pathpkg.Clean(pathpkg.Join(pathpkg.Dir(assetName), string(match[1])))
			if _, err := StaticAsset(resolved); err != nil {
				t.Errorf("%s references missing graph asset %q: %v", assetName, resolved, err)
			}
		}
	}
}

func TestTextBundleAssetsArePrecompressed(t *testing.T) {
	manifest := ChatAssetManifest()
	for _, name := range []string{manifest.EntryJS, manifest.EntryCSS[0], "dist/hub.js", "dist/hub.css", "dist/proxy.js", "dist/proxy.css", "dist/asset-manifest.json"} {
		stored, gzipped, err := EncodedAsset(name)
		if err != nil {
			t.Fatalf("EncodedAsset(%q): %v", name, err)
		}
		if !gzipped {
			t.Errorf("%s is embedded uncompressed; run the full frontend build", name)
			continue
		}
		raw, err := StaticAsset(name)
		if err != nil {
			t.Fatalf("StaticAsset(%q): %v", name, err)
		}
		decoded, err := gunzip(stored)
		if err != nil || !bytes.Equal(decoded, raw) {
			t.Fatalf("%s: stored gzip does not decode to StaticAsset content (err=%v)", name, err)
		}
		if _, err := StaticAsset(name + ".gz"); err == nil {
			t.Errorf("stored name %s.gz must not be addressable", name)
		}
	}
	for _, name := range manifest.Files {
		if strings.HasSuffix(name, ".woff2") {
			if _, gzipped, err := EncodedAsset(name); err != nil || gzipped {
				t.Errorf("font %s: gzipped=%v err=%v, want raw", name, gzipped, err)
			}
		}
	}
}

func TestProductionBundleSizeBudgets(t *testing.T) {
	budgets := map[string]struct{ raw, gzip int }{
		// Notification reconciliation/outbox messaging, the owned mobile voice
		// state machine, gallery/diff navigation, focused store modules, the
		// safe-point branch workflow, interactive worktree conflict recovery,
		// replayable SSE/long-poll server-event coordination, branch-tree
		// navigation, the paginated Recent/Projects sidebar, elastic streaming
		// presentation buffer, explicit response authority/transport state,
		// session approval-policy status/commands and their lazy settings modal,
		// authoritative mobile stream recovery, widget process lifecycle controls,
		// model capability-aware runtime controls, durable terminal/input-required
		// attention reconciliation, native commit review/editor controls, the
		// resumable server-authoritative shell collaboration transport/store,
		// inline tool media presentation, and the small eager Markdown review
		// toggle/loader are first-party shell code. The wterm terminal, preview body,
		// parser, source transport, and feature CSS remain in bounded lazy chunks.
		// Keep bounded headroom while still failing meaningful accidental regressions.
		// The bounded approval dialog, keyboard controls, and isolated streaming,
		// diff/voice boundaries, atomic rich-content preparation, session readiness,
		// and incremental transcript indexes are included in the post-cleanup
		// baseline of ~491.8 kB raw. Extension recovery, ordered loading and the
		// lazy Interface-settings entry add ~3.9 kB raw; the panel and its CSS
		// load only on demand. Allow modest headroom for the combined features
		// with bounded CSS headroom for responsive steering controls. Token-gate
		// wiring, verified credential replacement, and startup retry bring the
		// eager shell to ~499.4 kB; the gate UI and its CSS remain lazy-loaded.
		// Index-backed infinite history loading, revision/cancellation guards, and
		// visible-row anchoring and extension context snapshots bring the eager
		// shell to ~504.2/143.4 kB raw/gzip. Native picker touch containment
		// brings the shell to ~505.3/143.7 kB raw/gzip.
		// /stats command/API wiring and its lazy loader bring the eager shell
		// to ~506.6/144.0 kB. The modal and CSS stay separately bounded below.
		// The image viewer and its styles now load on demand. Its small loader
		// leaves the eager shell at ~503.2/142.9 kB raw/gzip, with separate budgets below.
		// Inline delegation progress is eager transcript code. Live semantic activity,
		// shared-clock quiet-state labels, and collapsed running previews bring the
		// eager shell to ~504.5/142.7 kB raw/gzip. Retain narrow raw headroom; the
		// compressed cap remains unchanged.
		// First-seen live transcript ordering adds ~0.74 kB to the eager store,
		// bringing it to ~505.52 kB. The history panel remains lazy.
		// Downloadable attachment chips add six inline MIME glyphs plus the
		// MIME/extension mapping tables to the eager transcript and composer,
		// bringing the shell to ~509.5/143.2 kB raw/gzip. The glyphs are inline
		// SVG in the shared registry, so no sprite asset or icon dependency
		// enters the graph.
		// The live voice session control plane adds the call-binding signals and
		// session_changed follow-along to the eager live store, the in-place
		// rebind/selection path to the app store, the panel's binding line, and
		// the superseded-echo/generation guards that keep a stale switch from
		// walking the UI backwards, bringing the shell to ~514.1/145.5 kB
		// raw/gzip.
		//
		// Headroom is set deliberately here rather than raised a little at a time.
		// The live-voice session work landed in three steps and each one left the
		// cap a few hundred bytes above the measurement, which stops being a budget
		// and becomes a tripwire: the next unrelated change fails on size without
		// having grown anything meaningfully. These caps sit ~1% above the measured
		// 514.1/144.2 kB, which still fails an accidental regression while leaving
		// room for an ordinary change.
		//
		// Subagent drill-down adds the child-session store (live tail polling,
		// attempt-discard handling and overflow recovery), the delegation context
		// surface, the subagent index and the delegated composer modes, bringing
		// the shell to ~535.1/151.3 kB. Same ~1% rule as above.
		//
		// Page-provided (WebMCP) tools add the eager tool discovery store, the
		// client-tool runner, and the run engine's tool-output continuation;
		// discovery must run at startup, so none of it can be lazy. That brings
		// the shell to ~527.0/153.9 kB raw/gzip. Same ~1% rule as above.
		//
		// Later conversation-management work left the shell at 534.5/155.9 kB,
		// already over that compressed cap. Server-ordered pinned conversations
		// then add the pinned section's pointer/touch drag, keyboard and menu
		// moves, and the store's optimistic save and rollback. The section is on
		// screen at startup, so the code is eager: ~542.1/158.4 kB. Same ~1%
		// rule as above.
		//
		// Server-ordered projects generalize that drag and optimistic save into
		// shared list and store helpers, and add the project header drag and the
		// keyboard and menu moves. The Projects view is on screen at startup too:
		// ~546.9/160.0 kB. Same ~1% rule as above.
		// The proxied node's Agents sidebar now follows the Hub's saved node order
		// and offers link drag, keyboard/menu moves, optimistic saves, and stale
		// read protection. Those controls are needed at startup: ~552.0/161.6 kB
		// raw/gzip, with roughly the same modest headroom as the other budgets.
		// Fast reopen restores the last-known workspace before any network
		// response, so the bounded IndexedDB cache, the workspace/discovery
		// records and their sanitizers must be in the entry: ~566.8/166.4 kB.
		// Modals opened by explicit user actions (settings, rename, goal, widgets,
		// branch paths, skills, project picker/assignment, worktrees) now load on
		// demand; agent approval/ask-user prompts and the side question stay
		// eager. That leaves the entry at ~527.3/155.2 kB. Same ~1% rule as above.
		// Detached-agent wait/continue cards keep validated child links through
		// live results and durable reloads; their small eager transcript parser
		// adds a little to the compressed shell.
		// show_media audio adds the shared audio card (native controls, download
		// fallback, decoder-error state), trusted-placeholder Markdown sanitizing
		// and the transcript-scoped single-player policy. Generated audio renders
		// inline in history, so it is eager: ~536.5/158.3 kB. Same ~1% rule.
		// Attention acknowledgement now requires presence evidence (focus,
		// recent input, transcript tail, and a dwell) plus explicit mark
		// seen/unread controls and seen-revision merging. The presence tracker
		// runs from startup, so it is eager: ~545.8/160.9 kB. Same ~1% rule.
		// Queued-job completion notices render as an eager transcript card:
		// ~551.8/162.4 kB. Same ~1% rule.
		// Sessions sidebar sizing and the shared accessible panel splitter are
		// eager shell code: measured 558.6/164.4 kB raw/gzip. Same ~1% headroom.
		// Deferring the changes/plan viewers until a panel opens reduces the entry
		// to 528.7/155.0 kB raw/gzip. Tighten the budget with the same ~1% headroom.
		// Icon drawings moved to the cached icons.svg sprite (drawn with <use>), and
		// text marks became sprite icons: 525.1/153.9 kB. Same ~1% rule.
		// Web thinking display adds eager source-independent display policy, browser
		// preference/detail state, replay/recovery reducers, command completions,
		// and accessible inline rows: measured 532.9/156.1 kB raw/gzip (level 6).
		// Keep the same ~1% measured headroom; no payload baseline is changed.
		// Display-only multi-user attribution adds conversion, bylines and viewer
		// controls: measured 538.1/157.85 kB raw/gzip (Go level 6). Keep the raw
		// cap; add only 300 bytes to the gzip allowance, not a new ~1% cushion.
		// The /agents command, its catalog endpoint and lazy loader: measured
		// 538.0/158.13 kB. Keep the raw cap; add 300 bytes of gzip allowance.
		// The modal and CSS stay separately bounded below.
		// Display-only user Markdown reuses the shared renderer, with an isolated
		// HTML/image policy: measured 538.71/158.65 kB raw/Go level-6 gzip.
		// Allow 500 raw/400 gzip bytes more, without resetting the ~1% cushion.
		// Turning widgets off in Settings adds an endpoint, a store action and
		// the launcher's list of widgets that are on (the switches load with
		// Settings): measured 539.23/158.90 kB. Allow 300 raw/100 gzip bytes more.
		// Smooth Hub node switches keep the last agent list for the next page,
		// delay the reconnecting notice and finish the cross-document view
		// transition once the workspace paints: +2.26/+0.84 kB over a 537.98/
		// 158.93 kB build, measuring 540.24/159.77 kB. Allow that and no more.
		// Restored-page reveal, JS-only extension hints and cache invalidation
		// bring the entry to 541.11/160.06 kB. Keep narrow headroom.
		// Composer model mentions (@model:) and their per-provider catalog
		// loading add +4.08/+1.45 kB over a 539.97/159.76 kB build, measuring
		// 544.05/161.22 kB. Raise both caps by that growth; keep narrow headroom.
		// Ordering catalog writes and reloading on provider changes bring the
		// entry to 544.49/161.54 kB raw/Go level-6 gzip.
		// Emoji suggestions keep only shortcode detection, the loader and composer
		// wiring eager: +2.03/+0.93 kB over a 541.93/160.57 kB build, measuring
		// 543.97/161.50 kB, inside the caps above.
		// Fork progress and views are lazy. Eager sidebar, transcript, tree
		// discovery and send-gate hooks leave 548.87/163.30 kB measured, or
		// 4.32/1.65 kB above the previous 544.55/161.65 kB caps.
		// Branching after user messages and /thread's eager context-choice
		// state measure 549.64/163.46 kB.
		// Inline file:// link rendering (slot hydration, Markdown click handler,
		// sessionFile endpoint, and lazy modal hook) measures 546.77/164.02 kB.
		// Keep the raw cap; add narrow gzip headroom while keeping the preview
		// modal and its styles lazy below.
		// Side-action admission and receipt hooks leave the rebased entry at
		// 547.58/164.34 kB. Keep the raw cap; the modal and exchange stay lazy.
		// The ask-user prompt's Cmd/Ctrl+Enter shortcut and its hint stay
		// eager with the prompt: 549.02/164.69 kB. Keep the raw cap.
		// Deleting attached files once the server has them, and finding ones left
		// behind, adds +0.69/+0.26 kB to a 543.66/164.61 kB build, measuring
		// 544.36/164.88 kB. Keep the raw cap; raise gzip by that growth only.
		// Voice handover eager wiring (in-memory dictation span tracking, mid-reply
		// Live launch control, and lazy handover upload/runner hooks; mic capture,
		// eligibility, and upload transport stay in lazy chunks) brings the build
		// to 548.21/165.98 kB. Keep the raw cap; raise gzip for that delta only.
		// Shared runtime resolution, guarded catalog commits and explicit Auto
		// take 545.95/166.17 to 549.41/167.13 kB. Moving composer completions,
		// live-voice session runtime, and branch creation operations into lazy
		// chunks brings dist/app.js down to 533.23/162.3 kB.
		"dist/app.js":                      {raw: 538_000, gzip: 164_500},
		"dist/chunks/FilePreviewModal.js":  {raw: 9_600, gzip: 3_800},
		"dist/assets/FilePreviewModal.css": {raw: 4_800, gzip: 1_500},
		"dist/chunks/branch-progress.js":   {raw: 7_700, gzip: 2_800},
		"dist/chunks/PathNotes.js":         {raw: 4_500, gzip: 1_800},
		"dist/chunks/BranchModals.js":      {raw: 9_500, gzip: 3_650},
		"dist/assets/path-notes.css":       {raw: 4_800, gzip: 1_550},
		// Only JavaScript extensions load the host; stock and CSS-only pages skip it.
		// Keep optional APIs in separate chunks; host: 1.73/0.92 kB raw/gzip.
		// Tool group decoration registration takes it to 1.80/0.95 kB.
		"dist/chunks/extension-host.js": {raw: 1_820, gzip: 965},
		// Open-chat activity phases load only with the JS host: measured
		// 1.82/0.99 kB raw/gzip.
		"dist/chunks/extension-activity.js": {raw: 1_900, gzip: 1_020},
		// One cost watch handles shared reads, opt-in agent detail and lifetime
		// cleanup across listeners: 1.95 kB raw, under 0.96 kB gzipped.
		"dist/chunks/extension-session-cost.js": {raw: 1_975, gzip: 960},
		// Bounded prompt navigation (ui.transcript) loads only with the JS host:
		// measured 5.61/2.02 kB raw/gzip.
		"dist/chunks/extension-transcript.js": {raw: 5_850, gzip: 2_150},
		// Skill files, drafts, AI generation and the file codec agents share:
		// measured 1.92/0.99 kB raw/gzip, loaded only by the JS host.
		"dist/chunks/extension-skills.js": {raw: 2_000, gzip: 1_050},
		// Session context policy registration and validation is loaded by the JS host only.
		"dist/chunks/extension-context-policies.js": {raw: 1_300, gzip: 650},
		// Title watchers, memory and jobs share the lazy extension transport.
		// On-demand job definitions and controls bring it to 4,169 / 1,829 bytes.
		"dist/chunks/extension-tools.js": {raw: 4_250, gzip: 1_850},
		// Agent files, native session navigation and project slots are only
		// imported by that lazy host. Keep them out of the stock shell.
		// The runtime controller registration brings this to 3.46/1.56 kB.
		// Tool group decoration mounts take it to 3.60/1.61 kB.
		"dist/chunks/extension-projects.js": {raw: 3_650, gzip: 1_700},
		// Runtime snapshots, selection and picker registration: 11.44/3.63 kB.
		"dist/chunks/extension-runtime-api.js": {raw: 11_500, gzip: 3_700},
		// Only database-enabled scripts load this chunk. The named operations,
		// shared watches and revision recovery measure 4.08/1.89 kB raw/gzip.
		"dist/chunks/extension-db.js": {raw: 4_200, gzip: 1_950},
		// Unicode/gemoji data and its search load at a composer shortcode's colon:
		// measured 344.65/53.17 kB.
		"dist/chunks/emoji-search.js": {raw: 345_000, gzip: 53_400},
		"dist/chunks/Panels.js":       {raw: 32_000, gzip: 11_000},
		// Every chat with labelled code loads these two, against a 250 ms deadline
		// for coloring it. Core and 18 common languages measure 85.58/27.91 kB (all
		// 76 were 302.19/99.34 kB); any other language is its own small chunk.
		"dist/chunks/highlight.js":      {raw: 86_500, gzip: 28_000},
		"dist/chunks/rich-highlight.js": {raw: 7_900, gzip: 2_400},
		// Draft image metadata and narrow viewer controls: 10.50/4.37 kB JS,
		// 6.72/1.97 kB CSS. Both remain lazy until a preview is opened.
		"dist/chunks/Lightbox.js":       {raw: 10_800, gzip: 4_500},
		"dist/assets/Lightbox.css":      {raw: 6_900, gzip: 2_050},
		"dist/chunks/ImageComments.js":  {raw: 11_500, gzip: 5_200},
		"dist/assets/ImageComments.css": {raw: 4_300, gzip: 1_420},
		// Pinch math and image clipboard operations load with the viewer, never chat startup.
		"dist/chunks/LightboxCopy.js":      {raw: 1_900, gzip: 960},
		"dist/chunks/lightbox-geometry.js": {raw: 1_100, gzip: 650},
		// The shell terminal: wterm's DOM renderer and Ghostty's VT core compiled to
		// WebAssembly, measuring 195.1/59.0 kB and 609.7/209.3 kB. Both load only
		// when a shell opens. wterm's own core must stay out (see vite.config.ts).
		"dist/chunks/ShellOverlay.js":  {raw: 197_000, gzip: 59_600},
		"dist/assets/ShellOverlay.css": {raw: 17_000, gzip: 4_300},
		"dist/assets/ghostty-vt.wasm":  {raw: 612_000, gzip: 211_000},
		// Original video file actions are optional; keep the transport out of startup.
		"dist/chunks/video-file-toolbar.js": {raw: 4_600, gzip: 2_200},
		// Editing and snapshot PNG checks load on pencil intent; other raster
		// formats are needed only if the user picks a screenshot.
		"dist/chunks/frame-markup-session.js":  {raw: 37_000, gzip: 14_500},
		"dist/assets/frame-markup-session.css": {raw: 9_900, gzip: 2_800},
		"dist/chunks/screenshot-preflight.js":  {raw: 2_200, gzip: 1_200},
		// Only Add to draft needs the PNG encoder and its bounded resampling loop.
		"dist/chunks/encode-marked-frame.js": {raw: 1_150, gzip: 680},
		// File-type glyphs and draft chips need not ship to text-only chats.
		"dist/chunks/attachment-icons.js": {raw: 2_900, gzip: 1_000},
		// Scroll controls, recovery and frame badges: 5.68/2.43 kB JS, 5.82/1.74 kB CSS.
		"dist/chunks/DraftAttachments.js":  {raw: 5_850, gzip: 2_500},
		"dist/assets/DraftAttachments.css": {raw: 6_250, gzip: 1_850},
		// The /agents catalog measured 2.69/1.22 kB JS and 2.98/1.04 kB CSS.
		"dist/chunks/AgentsModal.js":  {raw: 3_200, gzip: 1_450},
		"dist/assets/AgentsModal.css": {raw: 3_500, gzip: 1_250},
		"dist/chunks/StatsModal.js":   {raw: 8_000, gzip: 3_000},
		"dist/assets/StatsModal.css":  {raw: 5_000, gzip: 1_600},
		// The header context meter's details card measured 3.18/1.33 kB JS and
		// 2.53/0.95 kB CSS; it loads on the meter's first hover, focus or open.
		"dist/chunks/ContextCard.js":  {raw: 3_500, gzip: 1_500},
		"dist/assets/ContextCard.css": {raw: 2_800, gzip: 1_100},
		// Free dragging and snapping the effort slider, plus number keys in every submenu,
		// bring this lazy chunk to 11.17/4.41 kB.
		"dist/chunks/RuntimeSettings.js": {raw: 11_250, gzip: 4_450},
		// Opening MCP loads the server list; only Add loads the install form.
		// Allow small gzip variations from hashed imports (10,747 raw, 4,100–4,102 gzip).
		"dist/chunks/MCPModal.js":     {raw: 10_950, gzip: 4_120},
		"dist/chunks/MCPAddServer.js": {raw: 6_800, gzip: 2_900},
		"dist/assets/MCPModal.css":    {raw: 12_500, gzip: 3_100},
		// Attachment storage and transfer load only when a draft needs them, or
		// when startup finds saved files to sweep. Deleting copies the server has
		// brings them to 4.67/1.82 and 2.24/1.09 kB.
		"dist/chunks/composer-attachment-files.js": {raw: 4_750, gzip: 2_000},
		"dist/chunks/draft-blobs.js":               {raw: 2_700, gzip: 1_200},
		"dist/chunks/upload-attachment.js":         {raw: 1_700, gzip: 900},
		// The live panel's binding line, the transcript cross-fade that runs when a
		// voice switch swaps the session in place, and the subagent breadcrumb /
		// index / live-tail styling bring the sheet to ~178.1 kB. Same reasoning as
		// above: a cap that close to the measurement fails the next CSS change on
		// arithmetic rather than on bloat. Shared splitter focus/drag styling
		// and sidebar width limits measure 175.5/34.06 kB. The breadcrumb header
		// (project/worktree crumbs, project menu, two-row phone grid, MCP row in
		// the runtime popover) takes it to 177.0/34.39 kB; retain ~1% gzip headroom.
		// The header context meter's ring chip and tones are eager (its card's
		// styles load with the card): 178.2/34.68 kB.
		// Ordered-list marker clearance plus the sidebar's unsent-draft rows,
		// New chat draft dot and toast action button measure 179.95/35.02 kB.
		// Retain the draft feature's bounded raw and gzip headroom.
		// The Hub node-switch view transition rules measure 181.45/35.32 kB.
		// Corner radius tokens replace ~390 literal sizes; the longer var()
		// references measure 183.40/35.21 kB, so only raw grows.
		// Rules that only lazily loaded components use moved to feature sheets
		// those components import, measuring 119.34/24.54 kB.
		// Inline .file-link chip styles in transcript.css measure 121.66/25.06 kB;
		// the preview modal sheet stays lazy above.
		// Sticky .transcript-jump-banner positioning adds ~100 raw bytes: 122.10/25.13 kB.
		// The sidebar's Hub breadcrumb link takes it from 122.08/25.18 to
		// 122.44/25.25 kB. Moving runtime-menu and the remaining lazy-only
		// popover, branching, panel, modal, transcript, composer, and
		// completion-menu rules into their lazy feature sheets brings it to
		// 97.23/20.4 kB.
		"dist/app.css": {raw: 99_500, gzip: 21_200},
		// Measured after the completed standalone port: 67.7/21.5 KiB JS and
		// 16.7/4.1 KiB CSS. These limits retain modest growth headroom without
		// allowing chat-only rendering dependencies into the Hub graph. The
		// native-app sign-in approval flow brought JS to 72.5/23.5 KiB, and
		// steering sign-in off non-passkey origins (127.0.0.1 vs localhost) to
		// 72.6/23.5 KiB.
		//
		// The saved dashboard node order shares the chat's reorderable-list
		// hook (pointer/touch drag, now with grid geometry, page scrolling,
		// and keyboard/menu moves) and its optimistic, serialized saves with
		// rollback, and adds the card controls and store wiring: ~9.4 KiB raw,
		// all of it on screen at startup, bringing JS to 82.1/27.3 KiB. These
		// limits keep the same modest headroom as before.
		// The dashboard now paints a persisted last-known snapshot before any
		// request and applies each section as it lands; the shared IndexedDB
		// cache plus field allowlists add ~9.8 KiB: 97.9/31.9 KiB.
		// The online/offline/all node filter menu, its URL sync, and the
		// filtered-grid order merge take JS from 97.5/30.9 to 100.7/31.7 KiB
		// and CSS from 17.9 to 19.3 KiB.
		// Per-item "Mark seen" on review inbox rows, with its in-flight state
		// and reconciliation, takes JS to 105.5/34.5 KiB.
		// Preact 11.0.2 and Vite 8.3.5 measure 107.0/35.0 kB raw/gzip;
		// retain modest gzip headroom for the updated runtime and bundler.
		// The reorder hook's grid geometry, which only the Hub uses, moved to its
		// own module so the chat graph drops it: 107.51/35.29 kB.
		// The dashboard's "Now" lanes (needs you, running across nodes, to
		// review), replacing the two attention panels, plus the web UI
		// sidebar's conversation dots on node cards and delegations, take JS
		// to 109.11/36.14 kB and CSS from 20.35 to 22.29/5.65 kB.
		"dist/hub.js":  {raw: 109_350, gzip: 36_350},
		"dist/hub.css": {raw: 22_500, gzip: 5_850},
		// Standalone proxy only: schema-driven forms, draft/conflict handling,
		// stall guard and discovery preview take the two assets to ~359.5/123.7
		// and 92.8/19.5 kB raw/gzip. No YAML library or Chat/Hub budget change.
		// Remote MCP registration, review, per-client approval and recovery, and
		// the responsive catalog bring the two standalone assets to 408.4/138.6
		// and 100.9/20.8 kB. Keep the two-file contract and ~1% headroom.
		// The Debug tab's hidden-header pattern editor takes JS to ~413.0/140.4 kB.
		// The secrets table (row actions, menu, inline replace, narrow layout)
		// takes CSS from 101.8/21.0 to 105.0/21.6 kB; JS stays within budget.
		// The Admin model-price refresh then takes JS to ~417.6/141.8 kB.
		// Explaining a Home bar in two tabs (itemized cost and cache losses, and
		// a trace of its conversations) replaces the contributor table. It takes
		// JS to ~434.4/147.7 kB and CSS from 105.3/21.6 to 111.9/23.0 kB.
		// Shared provider limits add the Access editor, client spend breakdown,
		// reset and refusal states: JS 452.51/154.25 and CSS 120.94/24.83 kB.
		// Bedrock key-pair entry, regional runtime selection and the shared
		// model mapping editor take JS from 453.08/154.50 to 456.79/155.91 kB.
		// Keep under 1% headroom, with no extra assets or runtime dependencies.
		// Vite 8.4.6 (Rolldown 1.6.0) emits smaller but less compressible JS from
		// the same source: 457.01/156.04 to 455.97/157.56 kB. Keep the raw cap;
		// raise gzip by that growth only.
		// Provider/model refusal preview and per-client grant warnings take
		// the standalone JS from 456.05/157.58 to 457.88/158.20 kB.
		// Use existing raw headroom first; keep CSS and the two-file contract.
		"dist/proxy.js":  {raw: 458_000, gzip: 158_300},
		"dist/proxy.css": {raw: 122_000, gzip: 25_000},
	}
	for name, budget := range budgets {
		body, err := testBuildAsset(name)
		must.NoErr(t, err)
		var compressed bytes.Buffer
		writer, _ := gzip.NewWriterLevel(&compressed, 6)
		_, _ = writer.Write(body)
		_ = writer.Close()
		if len(body) > budget.raw || compressed.Len() > budget.gzip {
			t.Errorf("%s size raw/gzip = %d/%d, budget %d/%d", name, len(body), compressed.Len(), budget.raw, budget.gzip)
		}
	}
}

func TestBundlePolicy(t *testing.T) {
	js, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	for _, forbidden := range []string{"window.TermLLMApp", "preact/compat", "legacy-bridge", "./assets/highlight.css", "./assets/katex.css", "term-grid", "ghostty-vt"} {
		if bytes.Contains(js, []byte(forbidden)) {
			t.Errorf("production bundle contains forbidden compatibility path %q", forbidden)
		}
	}
	if bytes.Contains(js, []byte("__TERM_LLM_TEST__")) || bytes.Contains(js, []byte("__TERM_LLM_ENABLE_TEST_BRIDGE__")) {
		t.Fatal("production bundle contains browser test bridge")
	}
}

func TestExtensionChunksRemainLazy(t *testing.T) {
	body, err := StaticAsset("dist/asset-manifest.json")
	must.NoErr(t, err)
	var graph map[string]struct {
		File    string   `json:"file"`
		Imports []string `json:"imports"`
		IsEntry bool     `json:"isEntry"`
	}
	must.NoErr(t, json.Unmarshal(body, &graph))
	// Walk static imports only: the on-demand host may preload its policy and
	// skills chunks.
	var eager []string
	for key, chunk := range graph {
		// Hovering the stock runtime chip preloads its panel. It must not
		// transitively pull in the JavaScript extension host either.
		if chunk.IsEntry || strings.HasPrefix(chunk.File, "chunks/RuntimeSettings-") {
			eager = append(eager, key)
		}
	}
	seen := make(map[string]bool)
	for len(eager) > 0 {
		key := eager[len(eager)-1]
		eager = eager[:len(eager)-1]
		if seen[key] {
			continue
		}
		seen[key] = true
		chunk := graph[key]
		if strings.HasPrefix(chunk.File, "chunks/extension-context-policies-") || strings.HasPrefix(chunk.File, "chunks/extension-skills-") ||
			strings.HasPrefix(chunk.File, "chunks/extension-runtime-api-") || strings.HasPrefix(chunk.File, "chunks/extension-host-") {
			t.Fatalf("%s must not load through the chat entry or stock runtime picker", chunk.File)
		}
		eager = append(eager, chunk.Imports...)
	}
	lazy, err := testBuildAsset("dist/chunks/extension-skills.js")
	must.NoErr(t, err)
	for _, other := range []string{"dist/app.js", "dist/chunks/extension-host.js", "dist/chunks/extension-tools.js"} {
		body, err := testBuildAsset(other)
		must.NoErr(t, err)
		for _, marker := range []string{"/admin/skills/files", "/admin/ai/generate"} {
			if bytes.Contains(body, []byte(marker)) || !bytes.Contains(lazy, []byte(marker)) {
				t.Errorf("%s must appear only in the extension-skills chunk, not %s", marker, other)
			}
		}
	}
}

func TestPathNotesAssetsRemainLazy(t *testing.T) {
	for _, asset := range []struct{ eager, lazy, marker string }{
		{"dist/app.js", "dist/chunks/PathNotes.js", "path-notes-card-head"},
		{"dist/app.js", "dist/chunks/branch-progress.js", "Path notes were already saved."},
		{"dist/app.js", "dist/chunks/BranchModals.js", "branch-step-actions"},
		{"dist/app.css", "dist/assets/path-notes.css", ".path-notes-draft"},
	} {
		eager, err := testBuildAsset(asset.eager)
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) || !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s must appear only in %s, not %s", asset.marker, asset.lazy, asset.eager)
		}
	}
}

func TestLazyFeatureStylesStayOutOfAppCSS(t *testing.T) {
	for _, asset := range []struct{ lazy, marker string }{
		{"dist/assets/Panels.css", ".diff-comment-send-menu"},
		{"dist/assets/Panels.css", ".diff-row"},
		{"dist/assets/Panels.css", ".plan-progress-track"},
		{"dist/assets/syntax-highlight.css", ".hljs-keyword"},
		{"dist/assets/Worktrees.css", ".worktree-option-summary"},
		{"dist/assets/Worktrees.css", ".worktree-modal"},
		{"dist/assets/project-modals.css", ".project-browser-row"},
		{"dist/assets/project-modals.css", ".project-assign-modal"},
		{"dist/assets/SideQuestionModal.css", ".side-question-starters"},
		{"dist/assets/SideQuestionModal.css", ".side-question-modal"},
		{"dist/assets/UnconfirmedSends.css", ".unconfirmed-send-summary"},
		{"dist/assets/FilePreviewModal.css", ".file-preview-gutter"},
		{"dist/assets/popover-scroll.css", ".chip-popover"},
		{"dist/assets/BranchModals.css", ".branch-tree-modal"},
		{"dist/assets/ApprovalsModal.css", ".approval-mode-options"},
		{"dist/assets/GoalModal.css", ".goal-objective-input"},
		{"dist/assets/CommitModal.css", ".commit-modal"},
		{"dist/assets/widget-details.css", ".widgets-modal"},
		{"dist/assets/ToolDetails.css", ".tool-failure-reason"},
		{"dist/assets/CompactionPanels.css", ".compaction-status"},
		{"dist/assets/ComposerCompletions.css", ".slash-command-menu"},
		{"dist/chunks/katex.css", ".katex-display"},
	} {
		eager, err := testBuildAsset("dist/app.css")
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) || !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s must appear only in %s, not dist/app.css", asset.marker, asset.lazy)
		}
	}
	for _, asset := range []struct{ lazy, marker string }{
		{"dist/chunks/ComposerCompletions.js", "Composer completions"},
		{"dist/chunks/branch-operations.js", "Branch response did not identify the new conversation path."},
		{"dist/chunks/live-event-stream.js", "Live voice reported an error."},
	} {
		eager, err := testBuildAsset("dist/app.js")
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) || !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s must appear only in %s, not dist/app.js", asset.marker, asset.lazy)
		}
	}
}

func TestFilePreviewAssetsRemainLazy(t *testing.T) {
	for _, asset := range []struct{ eager, lazy, marker string }{
		{"dist/app.js", "dist/chunks/FilePreviewModal.js", "file-preview-modal"},
		{"dist/app.css", "dist/assets/FilePreviewModal.css", ".file-preview-gutter"},
	} {
		eager, err := testBuildAsset(asset.eager)
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) || !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s must appear only in %s, not %s", asset.marker, asset.lazy, asset.eager)
		}
	}
}

func TestLightboxAssetsRemainLazy(t *testing.T) {
	for _, asset := range []struct{ eager, lazy, marker string }{
		{"dist/app.js", "dist/chunks/Lightbox.js", "lightbox-view-controls"},
		{"dist/app.js", "dist/chunks/LightboxCopy.js", "Image copying unavailable"},
		{"dist/app.js", "dist/chunks/video-file-toolbar.js", "Ready. Tap Share video again."},
		{"dist/app.css", "dist/assets/Lightbox.css", ".lightbox-toolbar"},
	} {
		eager, err := testBuildAsset(asset.eager)
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) {
			t.Errorf("%s unexpectedly contains image viewer code/styles", asset.eager)
		}
		if !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s is missing image viewer code/styles", asset.lazy)
		}
	}
}

func TestCommitDialogRemainsLazy(t *testing.T) {
	eager, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	lazy, err := testBuildAsset("dist/chunks/CommitModal.js")
	must.NoErr(t, err)
	marker := []byte("Commit is disabled until repository status and staged files are reviewed again.")
	if bytes.Contains(eager, marker) {
		t.Error("dist/app.js unexpectedly contains commit dialog code")
	}
	if !bytes.Contains(lazy, marker) {
		t.Error("dist/chunks/CommitModal.js is missing commit dialog code")
	}
}

func TestComposerActionAssetsRemainLazy(t *testing.T) {
	for _, asset := range []struct{ eager, lazy, marker string }{
		{"dist/app.js", "dist/chunks/MCPModal.js", "No MCP servers yet"},
		{"dist/chunks/MCPModal.js", "dist/chunks/MCPAddServer.js", "Local command"},
		{"dist/app.js", "dist/chunks/MCPAddServer.js", "Local command"},
		{"dist/app.js", "dist/chunks/draft-blobs.js", "Attachment draft storage is unavailable in this browser."},
		{"dist/app.js", "dist/chunks/upload-attachment.js", "Missing linked upload token."},
		{"dist/app.css", "dist/assets/MCPModal.css", ".mcp-row-menu"},
	} {
		eager, err := testBuildAsset(asset.eager)
		must.NoErr(t, err)
		lazy, err := testBuildAsset(asset.lazy)
		must.NoErr(t, err)
		if bytes.Contains(eager, []byte(asset.marker)) {
			t.Errorf("%s unexpectedly contains %q", asset.eager, asset.marker)
		}
		if !bytes.Contains(lazy, []byte(asset.marker)) {
			t.Errorf("%s is missing %q", asset.lazy, asset.marker)
		}
	}
}

// Modals and menus opened by explicit user actions load on demand; a static
// import would fold one back into the entry. Agent approval/ask-user prompts stay eager.
func TestUserOpenedModalsRemainLazy(t *testing.T) {
	eager, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	for _, modal := range []struct{ chunk, marker string }{
		{"dist/chunks/SettingsModal.js", "Show archived sessions"},
		{"dist/chunks/RenameModal.js", "Improve title with AI"},
		{"dist/chunks/GoalModal.js", "Set a persistent objective"},
		{"dist/chunks/WidgetsModal.js", "Local widgets open in this tab."},
		{"dist/chunks/BranchModals.js", "Filesystem and tool side effects are not undone."},
		{"dist/chunks/SkillsModal.js", "skill-provenance"},
		{"dist/chunks/ProjectPicker.js", "Defaults to the folder name"},
		{"dist/chunks/ProjectAssignment.js", "Choose a sidebar group."},
		{"dist/chunks/Worktrees.js", "worktree-intro"},
		{"dist/chunks/ProjectMenu.js", "Close project menu"},
	} {
		lazy, err := testBuildAsset(modal.chunk)
		if err != nil {
			t.Fatalf("testBuildAsset(%q): %v", modal.chunk, err)
		}
		if bytes.Contains(eager, []byte(modal.marker)) {
			t.Errorf("dist/app.js unexpectedly contains %s code (%q)", modal.chunk, modal.marker)
		}
		if !bytes.Contains(lazy, []byte(modal.marker)) {
			t.Errorf("%s is missing its dialog code (%q)", modal.chunk, modal.marker)
		}
	}
}

func TestCompanionPanelViewersRemainLazy(t *testing.T) {
	eager, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	lazy, err := testBuildAsset("dist/chunks/Panels.js")
	must.NoErr(t, err)
	for _, marker := range []string{"diff-scope-chevron", "current-plan-checklist"} {
		if bytes.Contains(eager, []byte(marker)) {
			t.Errorf("dist/app.js unexpectedly contains panel viewer code (%q)", marker)
		}
		if !bytes.Contains(lazy, []byte(marker)) {
			t.Errorf("dist/chunks/Panels.js is missing panel viewer code (%q)", marker)
		}
	}
}

func TestLiveVoiceCallRemainsLazy(t *testing.T) {
	eager, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	lazy, err := testBuildAsset("dist/chunks/live.js")
	must.NoErr(t, err)
	// The WebRTC peer for live voice is only needed once a call starts, so it
	// must stay out of the eager shell every browser downloads.
	const marker = "oai-events"
	if bytes.Contains(eager, []byte(marker)) {
		t.Error("dist/app.js unexpectedly contains the live voice WebRTC peer")
	}
	if !bytes.Contains(lazy, []byte(marker)) {
		t.Error("dist/chunks/live.js is missing the live voice WebRTC peer")
	}
	endpoints, err := testBuildAsset("dist/chunks/live-endpoints.js")
	must.NoErr(t, err)
	const audioMarker = "X-Term-LLM-Live-Audio-Capability"
	if bytes.Contains(eager, []byte(audioMarker)) {
		t.Error("dist/app.js unexpectedly contains live audio endpoint configuration")
	}
	if !bytes.Contains(endpoints, []byte(audioMarker)) {
		t.Error("dist/chunks/live-endpoints.js is missing live audio endpoint configuration")
	}
}

func TestHubBundlePolicy(t *testing.T) {
	js, err := testBuildAsset("dist/hub.js")
	must.NoErr(t, err)
	for _, forbidden := range []string{
		"marked", "DOMPurify", "KaTeX", "highlight.js", "ghostty-vt", "WebRTC",
		"TERM_LLM_TEST", "mcp-store", "app-store", "chunks/",
	} {
		if bytes.Contains(js, []byte(forbidden)) {
			t.Errorf("standalone Hub bundle contains forbidden chat dependency marker %q", forbidden)
		}
	}
	if bytes.Contains(js, []byte("sourceMappingURL")) {
		t.Fatal("standalone Hub bundle references a source map")
	}
}

func TestChatAndHubAssetVersionScopes(t *testing.T) {
	versionFor := func(include func(string) bool) string {
		entries := []string{}
		for _, path := range logicalPaths("static") {
			if include(path) {
				entries = append(entries, path)
			}
		}
		hash := sha256.New()
		for _, path := range entries {
			body, _, err := readStored(path)
			must.NoErr(t, err)
			_, _ = hash.Write([]byte(path))
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write(body)
			_, _ = hash.Write([]byte{0})
		}
		return hex.EncodeToString(hash.Sum(nil))[:12]
	}
	chat := versionFor(func(path string) bool {
		return path != "static/dist/hub.js" && path != "static/dist/hub.css" &&
			path != "static/dist/proxy.js" && path != "static/dist/proxy.css"
	})
	hub := versionFor(func(path string) bool {
		return path == "static/dist/hub.js" || path == "static/dist/hub.css"
	})
	proxy := versionFor(func(path string) bool {
		return path == "static/dist/proxy.js" || path == "static/dist/proxy.css"
	})
	if AssetVersion() != chat {
		t.Fatalf("AssetVersion=%q, want chat-only scope %q", AssetVersion(), chat)
	}
	if HubAssetVersion() != hub {
		t.Fatalf("HubAssetVersion=%q, want exact Hub scope %q", HubAssetVersion(), hub)
	}
	if ProxyAssetVersion() != proxy {
		t.Fatalf("ProxyAssetVersion=%q, want exact proxy scope %q", ProxyAssetVersion(), proxy)
	}
	if AssetVersion() == HubAssetVersion() || AssetVersion() == ProxyAssetVersion() || HubAssetVersion() == ProxyAssetVersion() {
		t.Fatal("chat, Hub, and proxy asset scopes unexpectedly share an identity")
	}
}

func TestLazyChunksReuseCanonicalEntryModuleURL(t *testing.T) {
	importsEntry := false
	for _, name := range []string{
		"dist/chunks/markdown-preview-store.js",
		"dist/chunks/file-text.js",
	} {
		body, err := testBuildAsset(name)
		must.NoErr(t, err)
		importsEntry = importsEntry || bytes.Contains(body, []byte(`../`+strings.TrimPrefix(ChatAssetManifest().EntryJS, "dist/")))
	}
	if !importsEntry {
		t.Fatal("expected a lazy Markdown chunk to exercise the shared entry import contract")
	}
	rendered := string(RenderIndexHTML("/ui", ""))
	if !strings.Contains(rendered, `type="module" src="`+ChatAssetManifest().EntryJS+`"`) || strings.Contains(rendered, `src="dist/app.js?v=`) {
		t.Fatal("lazy chunks and the HTML entry must resolve app.js to one canonical module URL")
	}
}

func TestRenderIndexHTMLPreservesBootstrapAndModuleContract(t *testing.T) {
	const bootstrap = `<script>window.TERM_LLM_UI_PREFIX="/chat/nodes/alpha";</script>`
	rendered := string(RenderIndexHTML("/chat/nodes/alpha", bootstrap))
	if IconSprite() == "" {
		t.Fatal("the build must emit the hashed icon sprite the entry draws from")
	}
	for _, want := range []string{
		`<base href="/chat/nodes/alpha/">`,
		bootstrap,
		`href="` + ChatAssetManifest().EntryCSS[0] + `"`,
		`type="module" src="` + ChatAssetManifest().EntryJS + `"`,
		`<link rel="preload" href="` + IconSprite() + `" as="image" type="image/svg+xml">`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered index missing %q", want)
		}
	}
	if strings.Contains(rendered, `src="dist/app.js?v=`) {
		t.Fatal("entry module must keep the canonical URL imported by lazy chunks")
	}
	if strings.Index(rendered, bootstrap) > strings.Index(rendered, `src="`+ChatAssetManifest().EntryJS) {
		t.Fatal("injected Hub/bootstrap context must precede the deferred module")
	}
	if count := strings.Count(rendered, `<script type="module"`); count != 1 {
		t.Fatalf("first-party module entries = %d, want 1", count)
	}
	if strings.Contains(rendered, "dist/icons.svg") {
		t.Fatal("the icon sprite preload must name the hashed sprite")
	}
}

func TestIconSpriteIsAHashedPrewarmedAsset(t *testing.T) {
	sprite := IconSprite()
	if !IsHashedAsset(sprite) {
		t.Fatalf("icon sprite %q must be an immutable hashed asset", sprite)
	}
	if !slices.Contains(PrewarmAssetPaths(), sprite) {
		t.Fatalf("prewarm paths %v must include the icon sprite", PrewarmAssetPaths())
	}
	if !strings.Contains(string(RenderServiceWorker()), `"./`+sprite+`"`) {
		t.Fatal("the service worker must precache the icon sprite")
	}
}

func TestRenderServiceWorkerVersionsOnlyDirectShellAssets(t *testing.T) {
	rendered := string(RenderServiceWorker())
	for _, want := range []string{
		"term-llm-shell-" + AssetVersion(),
		"'./manifest.webmanifest?v=" + AssetVersion() + "'",
		"'./icon-512.png?v=" + AssetVersion() + "'",
		"'./badge-96.png?v=" + AssetVersion() + "'",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("service worker missing %q", want)
		}
	}
	for _, chunk := range []string{"app.js?v=", "vendor.js?v=", "highlight.js?v=", "katex.js?v=", "mcp.js?v="} {
		if strings.Contains(rendered, chunk) {
			t.Errorf("canonical stable URL %q must not appear in the hashed graph", chunk)
		}
	}
	if strings.Contains(rendered, "'./dist/app.js'") {
		t.Fatal("stable entry URL must not appear in the hashed asset list")
	}
	if strings.Contains(rendered, "hub.js") || strings.Contains(rendered, "hub.css") {
		t.Fatal("standalone Hub assets must stay outside the chat service-worker cache")
	}
}

func TestNotificationBadgeIsMonochromeAlphaPNG(t *testing.T) {
	data, err := StaticAsset("badge-96.png")
	must.NoErr(t, err, "StaticAsset(badge-96.png)")
	img, err := png.Decode(bytes.NewReader(data))
	must.NoErr(t, err, "decode badge-96.png")
	bounds := img.Bounds()
	if bounds.Dx() != 96 || bounds.Dy() != 96 {
		t.Fatalf("badge-96.png dimensions = %dx%d, want 96x96", bounds.Dx(), bounds.Dy())
	}
	for _, corner := range [][2]int{
		{bounds.Min.X, bounds.Min.Y},
		{bounds.Max.X - 1, bounds.Min.Y},
		{bounds.Min.X, bounds.Max.Y - 1},
		{bounds.Max.X - 1, bounds.Max.Y - 1},
	} {
		_, _, _, a := img.At(corner[0], corner[1]).RGBA()
		if a != 0 {
			t.Fatalf("badge corner (%d,%d) alpha = %d, want 0 (transparent background for Android status bar mask)", corner[0], corner[1], a)
		}
	}
	var transparent, opaque int
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			if a == 0 {
				transparent++
				continue
			}
			if a == 0xffff {
				opaque++
			}
			// Premultiplied RGBA for pure white (#ffffff) always has r == g == b == a.
			if r != a || g != a || b != a {
				t.Fatalf("badge pixel (%d,%d) premultiplied RGBA = (%d,%d,%d,%d), want monochrome white", x, y, r, g, b, a)
			}
		}
	}
	if transparent == 0 || opaque == 0 {
		t.Fatalf("badge alpha distribution transparent=%d opaque=%d, want both transparent background and opaque glyph", transparent, opaque)
	}
	wantBadge := "badge: new URL('./badge-96.png?v=" + AssetVersion() + "', self.registration.scope).href"
	if !strings.Contains(string(RenderServiceWorker()), wantBadge) {
		t.Fatalf("rendered service worker missing %q", wantBadge)
	}
}

func TestStaticAssetReturnsCopy(t *testing.T) {
	first, err := testBuildAsset("dist/app.js")
	must.NoErr(t, err)
	second, _ := testBuildAsset("dist/app.js")
	first[0] ^= 0xff
	if bytes.Equal(first, second) {
		t.Fatal("StaticAsset returned shared mutable storage")
	}
}

func TestRenderedAssetsAreGzipReadable(t *testing.T) {
	body, _ := testBuildAsset("dist/app.js")
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write(body)
	_ = writer.Close()
	reader, err := gzip.NewReader(&compressed)
	must.NoErr(t, err)
	decoded, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(decoded, body) {
		t.Fatalf("gzip round trip failed: %v", err)
	}
}

// Logical asset names keep lazy-content and budget assertions independent of
// build hashes. This helper is test-only: HTTP serving never aliases old URLs.
func testBuildAsset(name string) ([]byte, error) {
	if body, err := StaticAsset(name); err == nil {
		return body, nil
	}
	ext := pathpkg.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for _, file := range ChatAssetManifest().Files {
		if strings.HasPrefix(file, stem+"-") && strings.HasSuffix(file, ext) && len(strings.TrimSuffix(strings.TrimPrefix(file, stem+"-"), ext)) == 8 {
			return StaticAsset(file)
		}
	}
	return StaticAsset(name)
}

func TestChatManifestCompleteAndContentAddressed(t *testing.T) {
	manifest := ChatAssetManifest()
	if len(manifest.Files) < 30 {
		t.Fatal("incomplete asset graph")
	}
	for _, canonical := range []string{"dist/app.js", "dist/app.css", "dist/chunks/vendor.js", "dist/chunks/katex.js"} {
		if _, err := StaticAsset(canonical); err == nil {
			t.Errorf("stable build path still embedded: %s", canonical)
		}
	}
	for _, name := range logicalPaths("static/dist") {
		file := strings.TrimPrefix(name, "static/")
		if file == "dist/hub.js" || file == "dist/hub.css" || file == "dist/proxy.js" || file == "dist/proxy.css" || file == "dist/asset-manifest.json" {
			continue
		}
		if !IsHashedAsset(file) {
			t.Errorf("build file absent from hashed manifest: %s", file)
		}
	}
	rendered := string(RenderServiceWorker())
	for _, file := range manifest.Files {
		if !strings.Contains(rendered, `"./`+file+`"`) {
			t.Errorf("SW missing %s", file)
		}
	}
	for _, path := range PrewarmAssetPaths() {
		if !IsHashedAsset(path) {
			t.Errorf("prewarm not hashed: %s", path)
		}
	}
}

func TestSourceAssetPathsAndManifestCopies(t *testing.T) {
	manifest := ChatAssetManifest()
	originalEntryCSS := manifest.EntryCSS[0]
	manifest.EntryCSS[0] = "mutated"
	manifest.Files[0] = "mutated"
	copy := ChatAssetManifest()
	if copy.EntryCSS[0] != originalEntryCSS || copy.Files[0] == "mutated" {
		t.Fatal("manifest exposed mutable shared storage")
	}
	sourcePaths := SourceAssetPaths()
	for _, file := range sourcePaths {
		if _, err := StaticAsset(file); err != nil {
			t.Errorf("source path %s: %v", file, err)
		}
	}
	for _, file := range copy.Files {
		if strings.HasSuffix(file, ".js") || strings.HasSuffix(file, ".css") {
			index := sort.SearchStrings(sourcePaths, file)
			if index == len(sourcePaths) || sourcePaths[index] != file {
				t.Errorf("hashed source omitted: %s", file)
			}
		}
	}
}

func TestProxyAssetsStayStandalone(t *testing.T) {
	for _, name := range []string{"dist/proxy.js", "dist/proxy.css"} {
		if IsHashedAsset(name) {
			t.Errorf("proxy asset classified as chat: %s", name)
		}
		if slices.Contains(SourceAssetPaths(), name) {
			t.Errorf("proxy asset included in chat sources: %s", name)
		}
		if bytes.Contains(RenderServiceWorker(), []byte(name)) {
			t.Errorf("proxy asset included in chat SW: %s", name)
		}
	}
	js, err := StaticAsset("dist/proxy.js")
	must.NoErr(t, err)
	for _, marker := range []string{"preact", "DOMPurify", "KaTeX", "ghostty-vt", "chunks/", "sourceMappingURL"} {
		if bytes.Contains(js, []byte(marker)) {
			t.Errorf("proxy contains dependency marker %q", marker)
		}
	}
	if _, err := StaticAsset("dist/proxy.js.map"); err == nil {
		t.Fatal("proxy source map embedded")
	}
}

func TestServiceWorkerBypassesCredentialProxy(t *testing.T) {
	worker := string(RenderServiceWorker())
	for _, guard := range []string{"url.pathname === '/_proxy'", "url.pathname.startsWith('/_proxy/')", `^dist\/(hub|proxy)\.(js|css)$`} {
		if !strings.Contains(worker, guard) {
			t.Errorf("service worker missing proxy bypass %q", guard)
		}
	}
}
