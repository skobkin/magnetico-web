# Task 10 — automatic versioned schema migrations: implementation plan

**Status:** plan for owner review. Nothing here is implemented. Issue: #73 (release blocker for RC3). The crawler
telemetry (#72) is the first intended user of the mechanism and starts only after this plan is approved and the
mechanism is implemented and validated.

**Baseline:** tag `0.8.0-rc2` = commit `e73dfb3f` (2026-11-28 16:11:12 UTC). The schema code on `master` is exactly the
RC2 structure that production runs.

## 1. Current state (what exists in RC2)

| Schema | Created by | Version marker | Startup check today | Advisory key |
|---|---|---|---|---|
| `magneticod` | `migrate schema-init` (`persistence.InitSchema`) | `schema_version` = {1} | `persistence.VerifySchema`: exact objects, legacy families refused | `TorrentSchemaInit` |
| `magnetico_ingest` | `migrate ingest-schema-init` (`pgqueue.InitSchema`) | `ingest_version` = {1} | `pgqueue.VerifySchema`: version + crawler-registry structure | `IngestSchemaInit` |
| `magnetico_stats` (optional) | `migrate stats-schema-init` (`opstats.InitSchema`) | `stats_version` = {1} | `opstats.Verify`: exact tables, columns, keys; failure disables statistics | `StatsSchemaInit` |
| `magnetico_web` | `migrate web-schema-init` (`webschema.Init`) | `web_version` = {1} | `webschema.Verify`: exact structure + role privileges (`Runtime`/`Operator`) | `WebSchemaInit` |
| `magnetico_migration` (temporary) | `migrate torrents` (`state.InitRun`) | operational marker v1/v2 | `state.InspectOperationalSchema` | `MigrationRun` |

Every init is explicit, idempotent, runs in one transaction under its advisory lock, and refuses (never repairs) an
existing schema that is not exactly version 1. Nothing upgrades a schema. A new table or column therefore means
"drop and reinitialise", which is impossible for production data.

## 2. Design summary

1. One small runner package, `internal/schemamig`, applies an ordered list of migrations to one schema and records
   them in that schema's history table.
2. Each owning package embeds its own list (`persistence`, `internal/ingest/pgqueue`, `internal/opstats`,
   `internal/web/webschema`, `internal/migration/state`). The first entry of each list is the **RC2 baseline**.
3. Services migrate the schemas they own at startup, before they open listeners or start background work. Automatic
   migration is on by default and can be turned off.
4. An existing RC2 schema is **adopted**: the current exact structural verifier runs once, and if it passes, the
   baseline is recorded as applied without executing anything. Afterwards, ordinary startups compare history with the
   embedded list and do **no** exhaustive structural comparison.
5. Explicit initialisation stays: services never create an absent schema. The `migrate *-schema-init` commands create
   the baseline and then apply every later migration.

## 3. Migrations and identifiers

- Identifier: `YYYY_MM_DD_HHMMSS__short_description` (UTC, snake_case), validated by
  `^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$`. Example: `2026_11_29_004100__add_crawler_telemetry_schema`.
- Source: one embedded `.sql` file per migration, `migrations/<id>.sql` next to the owning package
  (`//go:embed migrations/*.sql`). The baseline is the exception: it is the existing Go DDL of the package (no copy
  that could drift), wrapped as a migration.
- Checksum: SHA-256 of the exact embedded bytes (for the baseline: of the DDL statements joined with a fixed
  separator). A unit test pins every published checksum; changing a published migration fails the test.
- Published migrations are immutable. A fix is a new migration.
- Transactional only, in the first version: each migration runs in one transaction together with its history
  insert. Statements that cannot run in a transaction (`CREATE INDEX CONCURRENTLY`) are not supported until a real
  need appears (decision D3).
- Ordering: by identifier. A new migration must sort after every published one of its schema. The runner refuses a
  pending migration that sorts **before** the newest applied one (an out-of-order list would apply in different
  orders on different upgrade paths). A repository test checks format, uniqueness and sorting of every list.

## 4. History table

One table per schema, created by the runner in the same transaction as the first recorded migration:

```sql
CREATE TABLE <schema>.schema_migrations (
    id          text        PRIMARY KEY CHECK (id ~ '^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$'),
    checksum    bytea       NOT NULL CHECK (octet_length(checksum) = 32),
    applied_at  timestamptz NOT NULL DEFAULT now(),
    duration_ms bigint      NOT NULL CHECK (duration_ms >= 0),
    app_version text        NOT NULL,          -- buildinfo version of the binary that applied it
    adopted     boolean     NOT NULL DEFAULT false  -- true only for an RC2 baseline recorded by adoption
);
```

Why per schema and not one central table (decision D1): the schemas have different owners and privileges; the
statistics schema is optional and documented as disposable (`DROP SCHEMA magnetico_stats CASCADE` must also drop its
history); `magnetico_migration` is dropped by `migrate cleanup`. A central table would outlive or contradict them.

The existing version tables (`schema_version`, `ingest_version`, `stats_version`, `web_version`, operational marker)
stay and stay at `{1}` (decision D2). They keep marking the 0.8.0 generation, the legacy-database guards keep reading
them, and RC2 binaries keep refusing a schema they do not understand (their exact verifiers fail on new objects).

## 5. The runner

```go
package schemamig

type Migration struct {
    ID  string
    SQL string        // executed as one multi-statement simple-protocol Exec
    sum [32]byte
}

type Set struct {
    Schema     string
    Migrations []Migration           // validated: format, unique, strictly sorted
    Adopt      func(ctx, pgx.Tx) error // exact RC2 verifier; nil for schemas without an RC2 predecessor
}

type Options struct {
    Apply       bool          // false: verify only (opt-out / restricted role)
    LockTimeout time.Duration // PostgreSQL lock_timeout per migration (default 5 s)
    LockRetries int           // retries after a lock timeout (default 3, jittered backoff)
    AppVersion  string
    Log         func(Event)   // structured progress events
}

func Run(ctx context.Context, pool *pgxpool.Pool, s Set, o Options) (Report, error)
func Status(ctx context.Context, q Querier, s Set) (Status, error) // read-only, for `migrate status` and dependents
```

`Run`, in order:

1. Acquire a **session** advisory lock on a dedicated connection (`pg_advisory_lock`, new registry key
   `advisory.SchemaMigrate`, one key for all schemas: migrations are rare and one key cannot deadlock). While
   waiting, log once after 5 s which backend holds it. The explicit `*-schema-init` commands take the same lock, so
   an init and a startup migration can never interleave. The lock is released when the connection closes, also on a
   crash.
2. Classify the schema (read-only):
   - absent → `ErrSchemaAbsent` (services: actionable "run `magnetico migrate <x>-schema-init`"; stats: disabled);
   - present, version marker ≠ {1} or legacy objects → refuse (existing errors, unchanged);
   - present without `schema_migrations` → **adoption candidate**;
   - present with `schema_migrations` → compare history.
3. Compare history with the embedded list:
   - an applied id not in the list → `ErrUnknownMigration` ("the database was migrated by a newer release; this
     binary does not downgrade");
   - an applied id with a different checksum → `ErrChecksumMismatch` (published migrations are immutable);
   - a pending id that sorts before the newest applied id → `ErrOutOfOrder`;
   - otherwise the pending list is the suffix of the embedded list.
4. Nothing pending → log "up to date", release the lock, done. No write, no DDL.
5. Pending and `Apply == false` → `ErrPending` with the list and the manual command.
6. Adoption (once per schema): in one transaction, `SET LOCAL lock_timeout`, run `Adopt` (the existing exact RC2
   verifier, frozen as `verifyRC2…`), create `schema_migrations`, insert the baseline with `adopted = true`. A
   mismatch rolls back and refuses with the verifier's details. No object is created, altered or dropped.
7. Apply each pending migration in its own transaction: `SET LOCAL lock_timeout`, execute the SQL, insert the history
   row (duration measured in Go), `COMMIT`. Log `[ok]` only **after** the commit returned. On any error: roll back,
   log `[failed]` with the PostgreSQL error code and message (the SQL is ours; no data values are logged), stop, and
   return the error. Earlier migrations of the same run stay committed; the failed one is not recorded.
8. A lock timeout (SQLSTATE `55P03`) is retried up to `LockRetries` times with jittered backoff, then reported as
   "the migration could not lock <table>: another session holds it; retried N times". This keeps an `ALTER TABLE` on
   a busy table from queueing behind a long query and blocking every request behind itself.

A re-run after any failure starts again from step 1: committed migrations are skipped by history, the failed one is
retried. An interrupted process (kill, OOM, power loss) leaves at most one open transaction, which PostgreSQL rolls
back, and a session lock, which the server releases with the connection.

## 6. Ownership and startup order

| Process | Migrates (owner) | Checks read-only (dependency) | Mandatory? |
|---|---|---|---|
| `ingest` | `magneticod`, `magnetico_ingest`, `magnetico_stats` if present | — | stats optional |
| `web` | `magnetico_web` | `magneticod` fully migrated | yes |
| `migrate *` (CLI) | `magnetico_migration` when the command opens it | `magneticod` fully migrated | yes |
| `migrate *-schema-init` | create baseline + apply all of that schema | as today | yes |
| `ingest crawler …`, `web user …` (operator CLI) | nothing | their schemas fully migrated | yes |

Startup sequence of a service: parse configuration → connect → migrate owned schemas in a fixed order
(`magneticod`, `magnetico_ingest`, `magnetico_stats` for ingest) → check dependencies → existing verification that
still applies (extension `pg_trgm`, role privileges, `fsync`, import complete) → start background work and listeners.

"Fully migrated" for a dependency = `Status` reports no pending, no unknown and no mismatched migration. A web process
that finds `magneticod` behind exits non-zero with: `schema magneticod is behind this release (pending: <ids>); it is
migrated by magnetico ingest: update and start ingest; this process exits and will be restarted`. No coordinator, no
polling loop: `restart: unless-stopped` retries.

**Statistics stay optional.** Absent `magnetico_stats`: statistics disabled, as today. Present: ingest migrates it. A
stats migration failure, unknown or mismatched stats history, or missing privileges disables statistics with one
error line and ingest continues (decision D7). The admin pages already show "statistics unavailable".

**Explicit initialisation stays.** No service creates an absent schema. The legacy safeguards are unchanged:
`magneticod` is only touched when `persistence`'s existing legacy-family checks pass and `schema_version = {1}`.

## 7. Configuration and CLI

| Setting | Default | Meaning |
|---|---|---|
| `MAGNETICO_INGEST_AUTO_MIGRATE` / `--auto-migrate` | `true` | apply pending migrations of the owned schemas at startup |
| `MAGNETICO_WEB_AUTO_MIGRATE` / `--auto-migrate` (YAML `web.autoMigrate`) | `true` | same for `magnetico_web` |
| `MAGNETICO_INGEST_MIGRATE_LOCK_TIMEOUT`, `MAGNETICO_WEB_MIGRATE_LOCK_TIMEOUT` | `5s` | `lock_timeout` per migration |

With auto-migration off, a service with pending migrations exits non-zero: `schema magnetico_web: 2 pending
migrations (<ids>); automatic migration is disabled: run magnetico migrate up --schema magnetico_web with a role that
owns the schema`.

New commands (same DSN flags and environment as the other `migrate` commands):

- `magnetico migrate status [--schema S|all]`: applied, pending, unknown and mismatched migrations per schema;
  read-only; exit 0 only when every present schema is up to date.
- `magnetico migrate up [--schema S|all] [--dry-run]`: the same runner as the services; `--dry-run` prints the plan
  and writes nothing. `magnetico_stats` is skipped when absent.

**Restricted runtime roles.** Before applying, the runner checks `has_schema_privilege(current_user, schema, 'CREATE')`
and table ownership of the objects a migration needs; without them it fails early with "role X cannot alter schema S:
run `magnetico migrate up` with the owning role, then start with MAGNETICO_…_AUTO_MIGRATE=false". The runtime
privilege checks (`webschema.Verify(Runtime)`, `opstats.MissingPrivileges`) add `SELECT` on `S.schema_migrations`,
which a restricted role needs to verify history. A separate migration DSN for services is not proposed now
(decision D6).

## 8. Logging

Ingest and the CLI print plain lines, web uses its `slog` logger with the same message text. Examples:

```
schema magnetico_web: 2 pending migrations (latest applied 2026_11_28_161112__rc2_baseline)
schema magnetico_web: applying 2026_11_29_004100__add_crawler_telemetry_schema
schema magnetico_web: [ok] 2026_11_29_004100__add_crawler_telemetry_schema (132 ms)
schema magnetico_web: up to date (2 migrations)
schema magneticod: adopting the existing 0.8.0-rc2 schema as 2026_11_28_161112__rc2_baseline (structure verified)
schema magnetico_ingest: [failed] 2026_12_03_101500__add_column_x after 5004 ms: SQLSTATE 55P03 lock timeout (retried 3 times); nothing was recorded
schema magnetico_stats: unknown migration 2027_01_10_090000__x in history (written by a newer release); statistics disabled
```

## 9. Container upgrade order

Arbitrary mixed versions are not supported; convergence after all containers run the same release is.

| Order | What happens | Converges? |
|---|---|---|
| ingest first | New ingest migrates `magneticod`, `magnetico_ingest`, `magnetico_stats`. The old web keeps running on its startup verification; if it restarts before being updated, its RC2 exact verifier may refuse the changed `magneticod` and it restart-loops (transient). Then the new web migrates `magnetico_web` and starts. | yes |
| web first | New web migrates `magnetico_web`. If the release changes `magneticod`, it finds it behind and exits with the message above, restart-looping until the new ingest has migrated it; then it starts. If the release does not change `magneticod`, it starts at once. The old ingest is unaffected by `magnetico_web` changes. | yes |
| Watchtower | Updates and restarts containers in any order; one of the two cases above. | yes |

Guideline for authors (not enforced): a migration of a schema read by both services (`magneticod`) should be additive
(expand first, contract in a later release) so the old process keeps working during the window.

The crawler has no database; its compatibility with ingest is the HTTP API and is out of scope.

## 10. RC2 adoption per schema

| Schema | Baseline id | Adoption verifier (frozen copy of today's code) |
|---|---|---|
| `magneticod` | `2026_11_28_161112__rc2_baseline` | `persistence.VerifySchema` logic (objects, `schema_version = {1}`, no legacy families) |
| `magnetico_ingest` | same id | `pgqueue.verifySchema` |
| `magnetico_stats` | same id | `opstats.verify` |
| `magnetico_web` | same id | `webschema.inspect` = `stateOK` |
| `magnetico_migration` | same id | exact v2 as validated by `state.EnsureOperationalSchema`; its existing exact-v1 → v2 upgrade (04A data) runs first and stays as it is |

The same id in every schema is intentional: history tables are per schema. After this change the verifiers are used
only for adoption and are renamed so that nothing calls them on an ordinary start.

**Schema equivalence test.** For every schema, "fresh init (baseline + all migrations)" and "RC2 DDL + adoption + all
migrations" must yield identical catalogs (tables, columns, types, defaults, constraints, indexes, triggers,
functions, privileges), compared with a catalog query (no `pg_dump` dependency). This replaces the exhaustive startup
comparison as the guard against drift between DDL and migrations.

## 11. Validation plan (maps the issue's list)

All on disposable PostgreSQL 17, representative fixtures, no production-sized rehearsal.

| Scenario | Test |
|---|---|
| Fresh installation | init commands + start ingest and web in-process: every history complete, catalogs equal the equivalence fixture. |
| RC2 adoption and upgrade | fixture built with the RC2 code path (the `0.8.0-rc2` DDL, frozen in the baseline) filled with real-shaped rows in every schema: torrents with blobs (`dev seed-torrents`), users, invitations, sessions, API and RSS tokens, crawlers, queue and quarantine rows, statistics buckets and snapshots, a migration run with errors. Start the new code with a synthetic later migration per schema; compare per-table row counts and ordered content digests before and after; history shows `adopted = true` baselines. |
| Repeated startup | second start: no transaction writes (history unchanged, `pg_stat_user_tables` counters unchanged for `schema_migrations`), log "up to date". |
| Concurrent attempts | N goroutines and two processes run `Run` at once; a hook pauses inside the first migration; exactly one applies each migration, the others wait and then report up to date. Deterministic (barrier, no sleeps). |
| Interrupted / failed migration | a synthetic migration that fails → rolled back, not recorded, exit non-zero; fixed list → next run applies it. `pg_terminate_backend` of the migrating session mid-transaction → nothing recorded, lock released, re-run succeeds. |
| Unknown / newer history | an extra id in history → `ErrUnknownMigration`, non-zero exit (mandatory) or statistics disabled (stats); a changed checksum → `ErrChecksumMismatch`. |
| Skipping versions | lists v1..v3, database at v1 → v2 and v3 applied in order in one start. Out-of-order pending → refused. |
| Restricted roles, manual mode | runtime role without `CREATE`: auto on → early privilege error; auto off → `ErrPending`; `migrate up` as owner → services start with the restricted role. |
| Web-first and ingest-first | CLI end-to-end with two builds: the normal binary and one built with a test-only tag that adds a synthetic `magneticod` and `magnetico_web` migration. Both orders: the web restart-loops at most until ingest has migrated, then both run; data digests unchanged. |
| Data preservation | covered by the digests above for torrents, users, invitations, tokens, crawler credentials, pending queues and statistics. |

Plus unit tests of identifier validation, checksum pinning, list sorting, history comparison and event logging, and a
repository check that every migration list is registered and every advisory key comes from `internal/advisory`.

## 12. Documents to change with the implementation

These normative texts currently forbid what this plan does and need the owner's approval:

- `docs/specs/postgresql-persistence-v2.md` §2 ("expected schema version … fail fast") and §6 ("no implicit legacy
  migrations or production-altering data conversion on startup"): keep the legacy prohibition, allow versioned 0.8.0
  migrations.
- `docs/specs/statistics-v1.md` and `AGENTS.md` ("Schemas are never repaired … `magnetico_stats` … never altered
  automatically"): "never repaired; upgraded only by versioned migrations".
- `docs/specs/web-v1.md` startup checks (§2.6 / §12): history instead of exact structure.

Operator documents: `UPGRADE.md` (RC2 → RC3: pull and restart, nothing manual; restricted-role path),
`docs/container.md` (restart policy, opt-out), `docs/web-deployment.md`, `docs/crawler.md` (ingest section),
`docs/operator-statistics.md`, `docs/testing.md` (new test classes), and `docs/projects_differences.md` (table,
rationale and diagrams: 0.8.0 gains automatic **versioned** migrations, distinct from the removed `tgragnato`
startup migrations).

## 13. Implementation steps (one PR, separate commits)

1. `internal/schemamig`: runner, identifiers, checksums, history, events, lock; unit and PostgreSQL tests with
   synthetic sets (concurrency, failure, unknown, out-of-order, lock timeout).
2. Baselines and adoption for the five schemas; frozen RC2 verifiers; schema equivalence test.
3. Startup integration: ingest (three schemas, stats degradation), web (own schema + dependency check), migrate CLI
   (operational schema), operator CLIs (check only); exit codes and messages.
4. `migrate status` / `migrate up`; settings `*_AUTO_MIGRATE`, `*_MIGRATE_LOCK_TIMEOUT`.
5. Privilege checks for restricted roles.
6. End-to-end upgrade tests (RC2 fixture, both container orders).
7. Documentation and the approved spec amendments.

No RC3 tag until the owner has reviewed the result. The telemetry schema (#72) then becomes the first real migration
(`magnetico_stats` or a new schema, per its specification).

## 14. Decisions for the owner

| # | Question | Recommendation |
|---|---|---|
| D1 | History table per schema or one central table? | Per schema (§4). |
| D2 | Keep the version tables frozen at {1}? | Yes; they mark the generation and keep RC2 binaries refusing. |
| D3 | Support non-transactional migrations now? | No; add when a migration needs one, with an explicit idempotency rule. |
| D4 | `lock_timeout` default and retries | 5 s, 3 retries with jitter, then fail. |
| D5 | Web when `magneticod` is behind: exit (restart policy) or wait in-process? | Exit non-zero, as the issue states. |
| D6 | Separate migration DSN for services with restricted roles? | Not now; manual `migrate up` + opt-out covers it. |
| D7 | Statistics migration failure: disable statistics or exit? | Disable statistics, ingest continues. |
| D8 | Should `migrate *` commands migrate `magnetico_migration` automatically? | Yes, same runner; the CLI owns it. |
| D9 | Spec amendments in §12 | Approve the direction; exact wording comes with the implementation PR. |
