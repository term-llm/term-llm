# SQLite migrations

SQLite schema versions are authoritative on normal read-write startup. A current database must take a marker-only fast path; physical schema inspection is reserved for migration slow paths and explicit diagnostics.

## Adding a migration

1. Update the fresh schema and bump the target version.
2. Append one ordered migration: positive version, non-empty description, non-nil callback.
3. Use a released-schema fixture; label synthetic fixtures. Compare fresh and migrated schemas with `sqliteutil.SchemaSignature`.
4. Test data preservation, rollback, and retry from the previous marker.
5. Publish the marker in the same `BEGIN IMMEDIATE` transaction as the migration. Never substitute startup reconciliation.
6. Document compatibility with the previous binary.

Migration lists must be checked with `sqliteutil.ValidateMigrations` in package tests. Slow paths acquire `sqliteutil.WithImmediateMigrationTx`, then re-read their marker and schema state on that locked connection before writing. A future marker is rejected before writes. Released migration numbers and meanings are immutable; production repairs always use a new version.

## Common changes

### Add a column

Put the column in the canonical `CREATE TABLE`. In the migration, call `sqliteutil.ColumnExists` and issue an explicit `ALTER TABLE ... ADD COLUMN` only when absent. Validate known legacy variants; do not swallow arbitrary “already exists” errors.

### Add an index

Put the index in the canonical schema and create it in the migration that owns its first published version. A current startup must not run `CREATE INDEX IF NOT EXISTS` as reconciliation.

### Change a trigger

Keep released trigger SQL frozen. A new migration drops/recreates the trigger and performs any required data backfill transactionally. The canonical fresh schema contains the latest definition.

### Backfill data

Perform the backfill in the same migration transaction as its schema change and marker update. Test meaningful old rows, defaults, row counts, and rollback—not only object existence.

### Rebuild a table

Use version-named, immutable table SQL. Create the replacement table, copy an explicit column list, verify behavior in tests, restore version-owned indexes/triggers, and drop the old table inside one transaction. Include rollback and content-preservation coverage. Never point a historical rebuild at a mutable canonical table definition.

## Mixed-binary rollout notes

- Session v49 adds only the singleton marker key and reconciles already-supported tables, indexes, and triggers. The immediately previous binary's `SELECT version`/`UPDATE schema_version SET version = ?` statements remain valid; that binary may still accept v49 because it predates future-version rejection.
- Memory v12 canonicalizes the existing tables and owns the already-supported vector index. Its key/value marker remains readable by the previous binary.
- File-history v3 adds a singleton marker key while preserving `SELECT version` and whole-table `UPDATE` compatibility.
- Jobs v1 adopts the existing jobs-v2 shape and adds a marker unknown to older binaries; the reconciled columns and indexes remain compatible with the immediately previous jobs code.
- Session v60 adds nullable `sessions.pin_order`, backfills existing pins in their last shown (activity) order, replaces the two v30 sidebar activity indexes with pin-aware equivalents, and recreates the metadata change trigger so rank changes reach other processes. The immediately previous binary rejects the v60 marker for read-write use; opened read-only it still lists sessions, ordering pins by activity without the replaced indexes.

- Session v63 adds child working directories, originating parent response IDs, generation-scoped delivery/collection, retained media, and independent wake suppression, with a partial pending-event index. The immediately previous v62 binary rejects v63 for read-write use. Its read-only lifecycle queries can read the original columns but do not understand completion delivery or retained media; do not share write access across versions.

- Session v64 adds nullable `sessions.model_policy` for inherited agent-model restrictions. Legacy rows remain unrestricted by inheritance; new child sessions carry the rules that applied at creation. The previous binary rejects the newer marker for read-write use. Stop older writers before upgrading and restore a backup to downgrade.

- Session v67 adds `push_subscriptions.client_kind`, constrained to `browser` or `app` and defaulting existing rows and omitted legacy enrollment inputs to `browser`. The immediately previous v66 binary rejects v67 for read-write use; its read-only push queries still work but cannot distinguish app enrollments. New binaries opened read-only against v66 treat all subscriptions as browser clients. Do not run old and new writers concurrently; stop older writers before upgrading and restore a backup to downgrade.

A process running an older binary concurrently with a new migrator is not granted write coordination beyond SQLite locking. Deploy one write-capable version at a time during these first marker transitions.

## Errors and operations

Migration errors should identify the store, observed and supported versions, migration version and description, and failed operation. Callback failures leave the previously committed marker safe. Lock acquisition uses the configured SQLite `busy_timeout`; expiry returns a retryable contextual error rather than spinning indefinitely.

Unknown unversioned schemas fail closed with a structural description and recovery guidance, without user data. Full corruption checking belongs to `term-llm doctor` (see the [user-facing documentation](https://term-llm.com/guides/debugging/#check-the-install-with-term-llm-doctor) and [`internal/doctor/README.md`](../doctor/README.md) for contributor notes), which also compares each database against the schema its migrations produce on a fresh install, and must not be added to normal startup.

- Session v75 renames the pre-release `sessions.prompt_cache_key` column to
  `cache_routing_id` in place, keeping values; elsewhere it is a no-op. The
  previous binary rejects v75 for writes; restore a backup to downgrade.

- Session v74 adds `sessions.cache_routing_id` for the cache routing ID forks
  inherit, with an empty default and no backfill. The previous binary rejects
  v74 for writes; restore a backup to downgrade. Read-only opens of v73 treat
  the ID as empty.

- Session v73 indexes visible messages without rewriting transcripts. Newer binaries read older databases without the index; restore a backup to downgrade writers.

- Session v72 records device-bound idempotency receipts for streamed linked tool
  handoffs alongside response lifecycle admission. It does not backfill receipts.
  The previous binary rejects v72 for read-write use; restore a backup to downgrade.

- Session v71 adds a transcript-anchored table for verified linked device tool
  handoffs. It does not backfill ownership from display authors. The previous
  binary rejects the v71 marker for read-write use; restore a backup to downgrade.

- Session v69 adds display-only message authors, session starters and an author
  directory. The v68 binary rejects v69 for read-write use; opened read-only it
  ignores the additional columns and table. Stop older writers before upgrading,
  and downgrade by restoring a backup. Older binaries also drop pairing approver
  snapshots when rewriting grants; affected devices must be paired again.

- Proxy v5 replaces the browser-pairing tables (`connect_requests`,
  `connect_managed`) with the native Claude token vault (`claude_vault`). The
  previous v4 binary rejects the v5 marker for read-write use. Stop older writers
  before upgrading, and downgrade by restoring a backup rather than opening the
  newer database with an older binary.

- Proxy v6 adds admin API key hashes and caller provisioning metadata, with a
  unique external ID for active clients. Existing callers stay browser-managed.
  The v5 binary rejects v6 for read-write use. Stop older writers before
  upgrading and restore a protected v5 backup to downgrade.

- Proxy v7 adds shared Claude operator enrollment. Existing native logins stay
  caller-scoped and are not promoted to shared logins. The v6 binary rejects
  the v7 marker; stop it before upgrading and restore a protected v6 backup
  to downgrade.

- Proxy v8 makes native subscription custody account-owned for Claude Code and
  Antigravity. It drops the caller-owned vault and retains existing routes,
  client tokens, grants, and shared Claude logins. Accounts that previously
  required a sign-in per device need one new operator sign-in after upgrade.
  Stop older writers before upgrading and restore a protected v7 backup to
  downgrade.

- Proxy v10 adds indexes for request method and outcome and a covering index for path
  substring filters, without changing stored rows. The v9 binary rejects the
  newer marker; stop older writers before upgrading and restore a protected v9
  backup to downgrade.

- Proxy v11 shortens stored labels that match old built-in defaults. It does
  not change schema objects, provider or route IDs, credentials, or grants.
  Operator YAML is not rewritten. The v10 binary rejects the newer marker;
  stop older writers before upgrading and restore a protected v10 backup to
  downgrade.

- Proxy v12 adds derived timeline rollups and invalidates them via triggers on
  `money_history`. It leaves frozen request and money evidence unchanged. The
  v11 binary rejects the newer marker for read-write use; stop earlier writers
  before upgrading, and restore a protected v11 backup to downgrade.

- Session v76 adds run checkpoints and credited session active time, with no
  historical backfill. The v75 binary rejects the newer marker for writes;
  stop older writers before upgrading, and restore a backup to downgrade.

- Session v77 repairs pre-release v76 databases missing `sessions.turn_active_fence`.
  It preserves existing fences and checkpoints; if the column was absent, older
  turns have no known fence and start at zero. A v76 binary rejects v77 for writes;
  restore a backup to downgrade.

- Session v78 adds `sessions.last_model_selection`, without backfilling turns.
  The v77 binary rejects v78 for writes; stop older writers before upgrading
  and restore a backup to downgrade. Read-only v77 opens have no observation.

- Proxy v13 adds `grants.client_values` for relay header values. Existing grants
  keep their authority and default to an empty JSON object; no values are
  backfilled. The v12 binary rejects v13 for read-write use. Stop older writers
  before upgrading and restore a protected v12 backup to downgrade.
