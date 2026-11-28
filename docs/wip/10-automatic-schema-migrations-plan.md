# Task 10 — automatic versioned schema migrations: implementation plan

**Status:** revision 2, for owner review. Nothing here is implemented. Issue: #73 (release blocker for RC3). The
crawler telemetry (#72) is the first intended user of the mechanism and starts only after this mechanism is
implemented and validated.

**Revision 2** applies the owner's review of revision 1. D1–D9 are approved (§16), with D8 restricted to mutating
commands. Changes from revision 1:

- read-only operations are preserved (§9);
- the RC2 baseline is frozen (§4);
- schema migrations are coordinated with the legacy migration run lock (§6);
- every schema validation consumer is covered, and web picks up statistics without a restart (§10);
- the advisory lock is released on every path (§7);
- an ambiguous COMMIT is reconciled from history (§8);
- adoption and verify-only behaviour are described correctly (§5);
- migrations are defined in Go source files (§3);
- explicit rollback is supported (§12);
- a `migrate schema` CLI namespace and consistent terminology are introduced (§2, §13).

Three new decisions, D10–D12, are in §16.

**Baseline:** tag `0.8.0-rc2` = commit `e73dfb3f` (2026-11-28 16:11:12 UTC). The schema code on `master` is exactly the
RC2 structure that production runs.

## 1. Current state (what exists in RC2)

| Schema | Created by | Version marker | Startup check today | Advisory key |
|---|---|---|---|---|
| `magneticod` | `migrate schema-init` (`persistence.InitSchema`) | `schema_version` = {1} | `persistence.VerifySchema`: exact objects, legacy families refused | `TorrentSchemaInit` (xact) |
| `magnetico_ingest` | `migrate ingest-schema-init` (`pgqueue.InitSchema`) | `ingest_version` = {1} | `pgqueue.VerifySchema`: version + crawler-registry structure | `IngestSchemaInit` (xact) |
| `magnetico_stats` (optional) | `migrate stats-schema-init` (`opstats.InitSchema`) | `stats_version` = {1} | `opstats.Verify` in the ingest writer and the web reader: exact tables and columns; failure disables statistics | `StatsSchemaInit` (xact) |
| `magnetico_web` | `migrate web-schema-init` (`webschema.Init`) | `web_version` = {1} | `webschema.Verify`: exact structure + role privileges (`Runtime`/`Operator`) | `WebSchemaInit` (xact) |
| `magnetico_migration` (temporary) | `migrate torrents` (`state.InitRun`) | operational marker v1/v2 | `state.EnsureOperationalSchema` (mutating commands; upgrades exact v1 to v2), `state.InspectOperationalSchema` (read-only commands) | `MigrationRun` (session) |

- Every schema initialisation is explicit and idempotent, and runs in one transaction under its advisory lock.
- An existing schema that is not exactly version 1 is refused, never repaired.
- Every RC2 verifier refuses an *unexpected relation* in its schema. An RC2 binary therefore refuses a schema that has
  a `schema_migrations` table. That matters for the container upgrade order (§11) and for rollback to RC2 (§12).
- Nothing upgrades a 0.8.0 schema today, except the 04A v1 → v2 upgrade of `magnetico_migration`. A new table or
  column therefore means "drop and reinitialise", which is impossible with production data.

## 2. Terminology

Code, log lines, CLI help and documentation use these four terms consistently:

| Term | Meaning | Commands |
|---|---|---|
| **Legacy data migration** | The one-time transfer from magnetico-web 0.7.x / original magnetico (torrents, PHP accounts), with its verification, retry, forensics and cleanup. Unchanged by this plan. | `migrate torrents [retry-errors]`, `migrate verify-decode`, `migrate verify-content`, `migrate users [verify]`, `migrate errors export`, `migrate cleanup` |
| **Schema initialisation** | Creating an absent 0.8.0 schema: the baseline, then every later schema migration. Unchanged commands. | `migrate schema-init`, `migrate ingest-schema-init`, `migrate stats-schema-init`, `migrate web-schema-init` |
| **Schema migration** | Applying the pending versioned migrations of an existing 0.8.0 schema, at service startup or explicitly. | `migrate schema up`, `migrate schema status` |
| **Schema rollback** | Explicitly reversing applied schema migrations, newest first. Never automatic. | `migrate schema down` |

"Adoption" names the one-time recording of the RC2 baseline in an existing RC2 schema (§5). The package is
`internal/schemamig`, and every log line starts with `schema migration` or `schema rollback`.

## 3. Migrations are Go definitions

Each migration is one Go source file. That file holds the migration's identifier, description, forward migration and
reverse migration. The runner sees this interface:

```go
package schemamig

type Migration interface {
    ID() string                                 // YYYY_MM_DD_HHMMSS__short_description
    Description() string                        // one line, shown by status, dry runs and logs
    Up(ctx context.Context, tx pgx.Tx) error    // forward migration, inside the runner's transaction
    Down(ctx context.Context, tx pgx.Tx) error  // reverse migration; ErrIrreversible when there is none
    Reversible() bool                           // explicit: false for the baseline and irreversible migrations
    DataLoss() string                           // what Down destroys ("" only when Reversible() is false)
}
```

A migration file is declarative and uses a small helper. Example: `internal/opstats/migrations/2026_12_05_120000__add_crawler_telemetry.go`:

```go
package migrations

var _ = register(schemamig.Def{
    ID:          "2026_12_05_120000__add_crawler_telemetry",
    Description: "crawler telemetry: 1-minute samples, 5-minute and hourly aggregates (#72)",
    Up: schemamig.SQL(
        `CREATE TABLE magnetico_stats.crawler_samples (...)`,
        `CREATE INDEX ...`,
    ),
    Down:     schemamig.SQL(`DROP TABLE magnetico_stats.crawler_samples`),
    DataLoss: "drops every crawler telemetry sample and aggregate",
})
```

- **Statements and procedural logic.** SQL statements are literals in the file. When a data transformation genuinely
  needs procedural logic, `Up` or `Down` is a function in the same file that works only through the given `pgx.Tx`, so
  it stays inside the transaction. An irreversible migration says `Down: schemamig.Irreversible("reason")`; its
  `Reversible()` is false.
- **One package per schema.** The packages are `persistence/migrations`, `internal/ingest/pgqueue/migrations`,
  `internal/opstats/migrations`, `internal/web/webschema/migrations` and `internal/migration/state/migrations`. Each
  exports an ordered, validated list.
- **Identifier.** The format is `YYYY_MM_DD_HHMMSS__short_description` (UTC, snake_case), validated by
  `^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$`. The file is named `<ID>.go`.
- **File names and build constraints.** A repository test checks that every migration file is built on every
  platform. A description that ends in a GOOS or GOARCH word (`_linux`, `_arm64`), or in `_test`, would otherwise turn
  the file name into a build constraint.
- **Ordering.** Migrations are ordered by identifier. A new migration must sort after every published one of its
  schema. The runner refuses a pending migration that sorts before the newest applied one: an out-of-order list
  would apply in different orders on different upgrade paths. A repository test checks format, uniqueness, sorting
  and registration of every list.

### Checksums and immutability

The checksum of a migration is the SHA-256 of its source file. Each migrations package embeds its own files
(`//go:embed *.go`), and the checksum of `<ID>.go` is computed from the embedded bytes after CRLF → LF normalisation.
`.gitattributes` pins `eol=lf` for these files. The bytes come from the source tree, not from the compiled code, so
the checksum is identical across builds, compilers and architectures.

Any change to a published file changes its checksum, including a change to its procedural logic. Three layers keep
that from passing silently:

1. **Pinned list.** Each package has a `checksums.txt` (`<ID> <sha256>`) and a unit test that compares it with the
   embedded files. A CI check against the merge target allows lines to be appended only: an existing line may not
   change or disappear.
2. **Closed logic.** A repository test (`go/types`) proves that a migration file references only its own file, the
   standard library, `pgx`/`pgconn` and the frozen `schemamig` helpers (`Def`, `SQL`, `Irreversible`). A migration
   that called `opstats.WindowMetricNames` or another package's DDL could change behaviour without changing its
   file, so such references fail the test.
3. **Runtime.** History records each checksum. A binary whose embedded checksum differs from the recorded one refuses
   the schema (`ErrChecksumMismatch`), so a modified published migration fails closed on every upgraded database
   instead of running differently.

Published migrations are immutable, including comments. A fix is a new migration.

Transactional only (D3): the runner wraps `Up` and `Down` in its transaction. Statements that cannot run in a
transaction (`CREATE INDEX CONCURRENTLY`) are not supported until a real need appears.

## 4. The frozen RC2 baseline

The first migration of every schema is `2026_11_28_161112__rc2_baseline`: irreversible, and with no `DataLoss`.

- **Frozen literal DDL.** Its file contains the RC2 DDL as literal statements, generated once from the `0.8.0-rc2` tag
  by a committed one-off script. The DDL is fully expanded: every `magnetico_stats` column that RC2 generates from
  `opstats.WindowMetrics`, `WindowSeconds` and the `tableSpec` definitions is written out, and so are the
  `magnetico_web` tracker seed and the role-independent `magneticod` objects. Nothing in the file refers to the
  living Go definitions. Adding a metric to `opstats.WindowMetrics` later can therefore not change the baseline or its
  checksum; it needs a new migration that adds the column.
- **Pinned catalog.** `testdata/rc2_catalog_<schema>.json` is a catalog snapshot (tables, columns, types, defaults,
  constraints, indexes, triggers, functions, sequences, comments) captured from the RC2 tag's initialisation by the
  same script and never regenerated. A test creates each schema from the baseline alone and compares its catalog
  with the snapshot.
- **The live verifiers become test oracles.** A drift test applies baseline + all migrations and checks the result
  with today's exact verifiers, kept as test helpers. This proves that the structure the runtime code expects (for
  example the statistics writer's column list built from `WindowMetrics`) equals the structure the migrations
  produce. It replaces the exhaustive startup comparison as the guard against drift between code and migrations.
- **Frozen adoption verifiers.** Adoption (§5) uses frozen copies of the RC2 verifiers (`verifyRC2…`). They compare
  against literal expected structures, not against the living Go definitions, so they cannot drift either. A test
  runs each against the baseline-only schema.
- **Pinned digest.** The baseline file's checksum is pinned like any other. The DDL text it was generated from is
  also pinned: a digest of the RC2 tag's rendered DDL, computed by the script and recorded in the test.

Once the runner exists, schema initialisation (`migrate *-schema-init`) runs baseline + all migrations through it. The
current creation code (`persistence.InitSchema`'s DDL, `opstats` `tableSpec.ddl()`, `webschema` DDL) is no longer used
to create schemas. The parts that runtime code reads (column lists, names) stay where they are and are covered by the
drift test.

## 5. History table, adoption and verify-only mode

One table per schema (D1):

```sql
CREATE TABLE <schema>.schema_migrations (
    id          text        PRIMARY KEY CHECK (id ~ '^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$'),
    checksum    bytea       NOT NULL CHECK (octet_length(checksum) = 32),
    applied_at  timestamptz NOT NULL DEFAULT now(),
    duration_ms bigint      NOT NULL CHECK (duration_ms >= 0),
    app_version text        NOT NULL,              -- buildinfo version of the binary that applied it
    adopted     boolean     NOT NULL DEFAULT false -- true only for an RC2 baseline recorded by adoption
);
```

The existing version tables (`schema_version`, `ingest_version`, `stats_version`, `web_version`, the operational
marker) stay at their values (D2). They mark the schema *generation* and are not the authoritative migration history.
The legacy-database guards keep reading them, and RC2 binaries keep refusing a schema they do not understand.

**Adoption** happens once per existing RC2 schema, and it **writes**: it creates `<schema>.schema_migrations` and
inserts the baseline row with `adopted = true`. It creates, alters and drops nothing else. It runs in one transaction
under the locks of §6:

1. `SET LOCAL lock_timeout`.
2. The frozen RC2 verifier proves the exact RC2 structure.
3. Create the history table and insert the baseline row.
4. `COMMIT`.

A verifier mismatch rolls back and refuses with the verifier's details. The schema is then byte-identical to before.

**Verify-only mode** (automatic schema migration disabled, or a read-only command) never writes. An RC2 schema that
still needs adoption stays untouched and produces an actionable diagnostic, for example:

```
schema migration magnetico_web: the schema is an 0.8.0-rc2 schema without migration history (adoption pending);
automatic schema migration is disabled: run `magnetico migrate schema up --schema magnetico_web` with the role
that owns the schema, then start again
```

The process then behaves as for any pending migration (§10): a mandatory schema exits non-zero, and statistics are
disabled.

The prohibitions stay:

- no modification of a legacy database (the `persistence` legacy-family checks and version markers run before any
  classification);
- no destructive repair: a mismatched schema is refused, never "fixed";
- no automatic downgrade: unknown, newer history is refused.

## 6. Lock order and coordination with the legacy data migration

| Lock | Kind | Held by |
|---|---|---|
| `MigrationRun` | session, dedicated connection | legacy data migration runs, for their whole lifetime: `torrents` (import and resume), `torrents retry-errors`, `verify-decode`, `verify-content`, `errors export`, `cleanup`; and, briefly, a schema migration of `magneticod` or `magnetico_migration` (below) |
| `SchemaMigrate` (new key in `internal/advisory`) | session, dedicated connection | every schema migration, schema rollback and schema initialisation, for its whole duration |
| `TorrentSchemaInit`, `IngestSchemaInit`, `StatsSchemaInit`, `WebSchemaInit`, `UsersMigration` | transaction | inside each migration or rollback transaction of the matching schema (`UsersMigration` for `magnetico_web`, next to `WebSchemaInit`); by the existing writers as today |

**Order: `MigrationRun` → `SchemaMigrate` → transaction locks.** Nobody takes them in another order:

- legacy data migration commands already hold `MigrationRun`, and then take `SchemaMigrate` for their own schema
  migration of `magnetico_migration`;
- the legacy users import takes only `UsersMigration` (transaction);
- services take `MigrationRun` (try only) before `SchemaMigrate`.

No cycle is possible.

**No schema change under a running legacy operation.** Before it migrates or rolls back `magneticod` or
`magnetico_migration`, the runner takes `MigrationRun` with `pg_try_advisory_lock` on its own dedicated connection and
holds it until those schemas are done.

- **Busy.** An import, retry, verification, export or cleanup is running. The runner refuses before any write: `schema
  migration magneticod: a legacy data migration operation is running on this database; the schema migration is
  postponed`. A service exits non-zero and its restart policy retries later. The legacy commands' "lock busy" message
  gains "or a schema migration".
- **Free.** No such operation can start until the runner releases the lock. `magnetico_ingest`, `magnetico_stats` and
  `magnetico_web` migrations do not need `MigrationRun`, because no legacy operation writes those schemas. The users
  import is serialised against `magnetico_web` migrations by `UsersMigration` inside both transactions, and it checks
  inside its transaction that `magnetico_web` history is exactly the list it knows.

**Incomplete imports and resume compatibility.**

- Ingest already refuses to start while a `migrate torrents` import is incomplete (`pgqueue.ErrImportIncomplete`).
  That check moves before any schema migration, so a service never migrates `magneticod` under an incomplete import.
- An operator can still run `magnetico migrate schema up --schema magneticod` between an interruption and a resume
  (`MigrationRun` is free then). That is allowed, under an authoring rule: a `magneticod` migration must keep the
  import's write path valid (additive changes, defaults for new `NOT NULL` columns), and every `magnetico_migration`
  migration must keep the run state of an interrupted run readable and resumable.
- A test interrupts an import running on the baseline schema, applies a synthetic later migration, resumes with the
  new binary, and passes `verify-content`.
- Resuming with an *older* binary after a newer one migrated is refused (unknown history: no downgrade).

## 7. The lock connection and its release

- **Dedicated connection.** The session advisory lock lives on a dedicated `*pgx.Conn` from `pgx.Connect`, never on a
  pooled connection. Returning a pooled connection to `pgxpool` keeps its PostgreSQL session, and its session locks,
  alive, so a pooled holder would leak the lock to whatever borrows that connection next. The migration and rollback
  transactions run on the same connection. If the connection dies, PostgreSQL rolls back its open transaction and
  releases its locks together. The pattern follows the existing `state.RunLock`.
- **Bounded acquisition.** The runner polls `pg_try_advisory_lock` every 250 ms (jittered), with no blocking
  `pg_advisory_lock` call to cancel. After 5 s it logs once which backend holds the key (`pg_locks` +
  `pg_stat_activity`: pid, application name, state; no query text). Context cancellation stops the wait between
  polls. The total wait is bounded by `…_SCHEMA_MIGRATE_WAIT` (default 10 min for services; the CLI waits until
  interrupted unless `--wait` is given). When the bound expires, a service exits non-zero.
- **Release on every path.** A `defer`, registered right after the connection is opened, runs on success, error,
  context cancellation and panic. It runs `pg_advisory_unlock` for each key held, under a fresh
  `context.WithTimeout(context.Background(), 5 s)`, because the caller's context may already be cancelled. Then it
  **always closes the connection** under another fresh 5 s context. Closing sends Terminate and ends the backend, which
  releases every session lock even if the unlock failed or was never reached. The connection is not reused.
- **A half-open connection** (network loss, frozen client) is what can keep a lock after the client gave up. The lock
  connection therefore sets per-session TCP keepalives (`tcp_keepalives_idle = 30`, `tcp_keepalives_interval = 10`,
  `tcp_keepalives_count = 3`), so the server ends such a backend within about a minute. Migration transactions also
  set `idle_in_transaction_session_timeout` (60 s) so that a stuck client cannot hold table locks.
- **Lock loss.** Any error on the lock connection counts as lock loss. The runner stops; the open transaction cannot
  commit on a dead connection.
- **Documented bounds:** waiting ≤ `…_SCHEMA_MIGRATE_WAIT`, release ≤ 10 s on the client side, and a server-side
  backstop of about 60 s for a dead client.
- **Tests:** cancellation while waiting, during a migration and after the last one; a failing migration; a panic in
  `Up`; and `pg_terminate_backend` of the lock session. After each, another session sees no advisory lock with the key
  in `pg_locks` and no backend of the runner in `pg_stat_activity`, and a new run acquires the lock immediately.

## 8. Runner algorithm, failures and ambiguous COMMIT

`Run(ctx, conn, set, opts)`, under the locks:

1. **Classify (read-only).**
   - absent → `ErrSchemaAbsent` (services: "run `magnetico migrate <x>-schema-init`"; statistics: disabled);
   - legacy objects, or a version marker other than the 0.8.0 generation → refuse (existing errors, unchanged);
   - present without `schema_migrations` → adoption candidate (§5);
   - present with `schema_migrations` → compare history.
2. **Compare history with the embedded list** (read-only):
   - an applied id not in the list → `ErrUnknownMigration` ("migrated by a newer release; this binary does not
     downgrade");
   - a different checksum → `ErrChecksumMismatch`;
   - a pending id sorting before the newest applied one → `ErrOutOfOrder`;
   - otherwise the pending list is a suffix of the embedded list.
3. **Up to date** → log once, release, done. No write, no DDL.
4. **Pending in verify-only mode** → `ErrPending`, which lists the ids and the manual command. Nothing is written.
5. **Adoption if needed** (§5), then **each pending migration in its own transaction**, in this order:
   1. `SET LOCAL lock_timeout`, `SET LOCAL idle_in_transaction_session_timeout`, and the schema's transaction lock.
   2. **Insert the history row first**, with `duration_ms = 0`.
   3. Run `Up`.
   4. Update `duration_ms`, measured in Go.
   5. `COMMIT`.

   Inserting the history row first is a structural guard: if the migration was in fact already applied, the primary
   key rejects the insert before `Up` runs, and the transaction rolls back. A migration can therefore never be
   executed twice.
6. **`[ok]`** is logged only after `COMMIT` returned success.
7. **A lock timeout** (SQLSTATE `55P03`) inside the transaction, before `COMMIT`, is retried up to 3 times with
   jittered backoff (D4). Then the runner fails with "could not lock <relation>: another session holds it; retried
   3 times".
8. **Any other error before `COMMIT`** → rollback, `[failed]` with the SQLSTATE and message (the SQL is ours, and no
   data values are logged), stop, return. Earlier migrations of this run stay committed, and the failed one is not
   recorded.

**Ambiguous COMMIT.**

- **What can happen.** If the connection fails while `COMMIT` is in flight, or its result is lost, the transaction
  may or may not have committed. The runner never retries and never assumes either outcome. It logs `schema migration
  <schema>: [unknown] <id>: the connection failed during COMMIT; the outcome is reconciled from history at the next
  run`, stops (the connection is gone, so its locks are released), and returns `ErrCommitOutcomeUnknown`. The process
  exits non-zero.
- **Reconciliation.** The DDL and the history row commit or roll back together. The next run reads history under the
  lock: if the commit happened, the id is applied and skipped; if not, it is pending and applied once. The
  history-first insert rejects even a mistaken second attempt.
- **Focused test.** A TCP proxy between the runner and PostgreSQL, in the style of the existing
  `verify_ambiguous_finish_test.go` `finishProxy`, forwards `COMMIT`, lets the server commit, and cuts the connection
  before the reply reaches the client.
  - The run returns `ErrCommitOutcomeUnknown` and logs `[unknown]`, never `[ok]`.
  - A second run logs "up to date" for that id, and history contains it exactly once.
  - The migration's effect exists once: its `Up` creates a table and inserts a row with a unique key.
  - The mirror case cuts the connection before `COMMIT` reaches the server. History lacks the id, and the second run
    applies it once.

A re-run after any failure starts again from the classification. An interrupted process (kill, OOM, power loss)
leaves at most one open transaction, which PostgreSQL rolls back, and session locks, which the server releases with
the backend.

## 9. Read-only operations stay read-only

Opening `magnetico_migration` does not by itself migrate it. Only commands that already write operational state may
apply its pending migrations (D8, restricted), and only while they hold `MigrationRun` (§6). Read-only commands never
write, adopt or migrate any schema:

| Command | Class | `magnetico_migration` | Other schemas |
|---|---|---|---|
| `migrate torrents` (import, resume) | mutating (writes runs, errors, target data) | adoption + pending migrations, after the existing exact-v1 → v2 upgrade | `magneticod` must be up to date (read-only check; else `ErrPending` naming `migrate schema up --schema magneticod`) |
| `migrate torrents retry-errors` | mutating | as above | as above |
| `migrate verify-decode`, `migrate verify-content` | mutating on operational state only (verification runs and issues); read-only on torrent data | as above | read-only check |
| `migrate cleanup --execute` | mutating (drops the schema with its history) | none: the gates accept any schema version this binary knows; unknown history refuses | read-only check |
| `migrate cleanup` (default preview, `--dry-run`) | read-only | read-only status only | none |
| `migrate errors export` | read-only forensic export (fail-open) | read-only status: exports what exists for every version this binary knows (pending migrations reported in the header); unknown history is reported and only the baseline tables are exported | none |
| `migrate users --dry-run`, `migrate users verify` | read-only | none | `magnetico_web` read-only status |
| `migrate users` (final run) | mutating (`magnetico_web` data) | none | `magnetico_web` must be up to date (checked inside its transaction under `UsersMigration`) |
| `migrate schema status`, `migrate schema up --dry-run`, `migrate schema down --dry-run` | read-only | read-only status | read-only status |

The read-only status (`schemamig.Status`) uses only `SELECT`s in a `READ ONLY` transaction, never takes
`SchemaMigrate`, and works with a role that has only `USAGE` + `SELECT`. Tests run every read-only command against a
schema with pending migrations, with adoption pending, and with unknown history. Each test asserts that
`pg_stat_user_tables` write counters, `pg_class` and the history are unchanged.

## 10. Startup, ownership and every validation consumer

| Process | Migrates (owner) | Checks read-only (dependency) | On failure |
|---|---|---|---|
| `ingest` | `magneticod`, `magnetico_ingest`, `magnetico_stats` if present | — | mandatory schemas: exit non-zero; statistics: disabled, ingestion continues (D7) |
| `web` | `magnetico_web` | `magneticod` up to date; `magnetico_stats` status per request cache (below) | exit non-zero (D5) |
| legacy migration commands | `magnetico_migration` (mutating commands only, §9) | `magneticod` / `magnetico_web` up to date | exit non-zero |
| `migrate *-schema-init` | create baseline + apply all of that schema | as today | exit non-zero |
| `ingest crawler …`, `web user …`, `web tracker …`, `dev seed-torrents` | nothing | their schemas up to date | exit non-zero |

Service startup, in order:

1. parse configuration;
2. connect;
3. legacy guards (including `ErrImportIncomplete` for ingest);
4. schema migration of the owned schemas, in a fixed order: `magneticod`, `magnetico_ingest`, `magnetico_stats`;
5. dependency checks;
6. the checks that still apply: `pg_trgm`, role privileges, `fsync`;
7. background work and listeners.

**Every exact-structure verifier is replaced at its call sites**, so that a successfully migrated schema is never
rejected afterwards by an RC2-era verifier:

| Call site today | Becomes |
|---|---|
| `persistence.VerifySchema` (`MakeDatabase`/`verifyStartup`, `webdb`, `webschema` init, `pgqueue` init, `ingest crawler` CLI, legacy migration preflights and `target.VerifySchema`) | `magneticod` history status (up to date) + `pg_trgm` + legacy guards |
| `pgqueue.VerifySchema` | `magnetico_ingest` history status |
| `webschema.Verify(Runtime/Operator)`, `webschema.VerifyIn` | `magnetico_web` history status + the existing privilege checks (now also `SELECT` on `schema_migrations`) |
| `opstats.Verify` in the **ingest statistics writer** (`prepare`) | `magnetico_stats` history status + `MissingPrivileges(RoleIngest)` |
| `opstats.Verify` in the **web statistics reader** (`schemaState`) | `magnetico_stats` history status + `MissingPrivileges(RoleWeb)` |
| `state.EnsureOperationalSchema` (mutating commands) | existing v1 → v2 upgrade, then adoption + pending schema migrations |
| `state.InspectOperationalSchema` (read-only commands) | read-only history status (§9) |

The exact verifiers survive only as the frozen adoption verifiers (§4) and as test oracles. A repository test fails
if production code outside adoption calls them.

**Web statistics without a web restart.** The web reader already re-evaluates `schemaState` inside its cached
computations: overview every 10 s, series and crawler pages every 60 s. With history status it distinguishes:

- **up**: history equals web's list;
- **uninitialised**: absent;
- **pending**: "the statistics schema is being upgraded by ingest; statistics return once ingest runs this release";
- **unavailable**: unknown history from a newer release, a checksum mismatch, or missing privileges.

When web starts before ingest, its statistics show *pending* and become available at the first cache refresh after
ingest has committed the migration, without a web restart. A test covers it: start web, see pending, run the stats
migration from another connection, advance the cache clock, see up. The ingest writer already re-runs `prepare` on
every flush attempt while it is not ready (one log line per state change), so a second, older ingest instance that
finds newer statistics history disables its statistics with one line and keeps ingesting.

**Explicit initialisation stays.** No service creates an absent schema.

## 11. Container upgrade order and multiple instances

Arbitrary mixed versions are not supported; convergence after all containers run the same release is.

| Order | What happens | Converges? |
|---|---|---|
| ingest first | The new ingest migrates `magneticod`, `magnetico_ingest` and `magnetico_stats`. The old web keeps serving with its startup verification done. If it restarts before being updated, its RC2 verifier refuses `magneticod` (the new `schema_migrations` table is an unexpected relation) and it restart-loops until updated (transient). The new web then migrates `magnetico_web` and starts. | yes |
| web first | The new web migrates `magnetico_web`. If the release changes `magneticod`, the web finds it behind, exits non-zero with an actionable message and restart-loops until the new ingest has migrated it. If the release does not change `magneticod`, the web starts at once. Its statistics show *pending* until ingest has migrated `magnetico_stats` (§10). | yes |
| several ingest instances | The first new instance to take `SchemaMigrate` migrates. The others wait on the lock and then find the schemas up to date. Old instances keep running on the migrated schema until they are updated, which is why `magneticod` and `magnetico_ingest` migrations must be additive (rule below). | yes |
| Watchtower | Updates and restarts containers in any order: one of the cases above. | yes |

**Authoring rule** (checked in review): a migration of a schema used by both services or by several instances
(`magneticod`, `magnetico_ingest`) is additive: expand first, contract in a later release, so that the previous
release keeps working during the window.

The crawler has no database; its compatibility with ingest is the HTTP API and is out of scope.

## 12. Explicit schema rollback

Rollback is an explicit operator action and never part of startup.

```
magnetico migrate schema down --schema S (--to <ID> | --steps N) [--dry-run] [--drop-history] [--allow-other-sessions]
```

- **Order.** Applied migrations are rolled back newest first, down to (excluding) `--to`, or the last `N`.
- **Before anything runs,** the whole sequence is checked. If any migration in it is irreversible, the command
  refuses with its id and reason, and nothing runs. The RC2 baseline is irreversible, so `--to` can never go below it.
- **Each step is one transaction:**
  1. `SET LOCAL` timeouts and the schema's transaction lock;
  2. **delete the history row first** (exactly one row, or abort);
  3. run `Down`;
  4. `COMMIT`.
- **Same guarantees as forward migrations:** `SchemaMigrate`, `MigrationRun` for `magneticod`/`magnetico_migration`,
  the lock connection of §7, lock-timeout retries, `[ok]` only after `COMMIT`, and ambiguous-COMMIT reconciliation
  (the next run reads history: a step that committed is gone from it).
- **Failure.** A failing `Down` rolls back with its history row intact. Earlier steps of the run stay rolled back, and
  the command exits non-zero. A re-run continues from the current history.
- **Data loss.** Every reversible migration states what `Down` destroys (`DataLoss`; empty is not allowed). The dry
  run prints the sequence with each id, description and data-loss statement. The real run prints them again before
  starting.
- **Dry run.** `--dry-run` reports the proposed rollback sequence, or the refusal, with read-only status only. It
  writes nothing and takes no lock.
- **Other sessions.** A newer service that restarts would re-apply the rolled-back migrations. The command therefore
  refuses while other client backends are connected to the database, unless `--allow-other-sessions` is given. This
  is the same check `migrate users` makes on its source. The operator guide says: stop the services, or set
  `…_SCHEMA_AUTO_MIGRATE=false`, before rolling back.
- **Use the newer binary.** Rollback must be performed with the **newer binary** (the one that knows the `Down` code)
  **before** deploying the older version. The older binary does not know the newer migrations and refuses their
  history (no downgrade).
- **Rolling back to RC2** (D10). RC2 binaries refuse any schema that contains `schema_migrations` (§1). With history
  reduced to the adopted (or freshly initialised) baseline, `--drop-history` drops `schema_migrations` in one
  transaction. Before committing, that transaction runs the frozen RC2 verifier and refuses if the remaining
  structure is not exactly RC2. Only this flag removes a history table. Afterwards the schema is an exact RC2 schema
  again, and the next 0.8.x start adopts it again.

**Rollback tests:**

- forward → rollback → forward for a synthetic reversible migration per schema, with catalog and data digests compared
  at each step;
- an irreversible migration in the sequence → refusal before any change;
- a `Down` that fails → rolled back, history intact, re-run succeeds after the fix;
- ambiguous COMMIT of a rollback step (proxy) → reconciled;
- **the previous version can use the restored schema:**
  - after rolling back a synthetic migration, a binary built with a test-only tag that lacks that migration starts
    against the schema;
  - after `--drop-history`, the frozen RC2 verifier accepts every schema;
  - during validation (not in CI), the actual `0.8.0-rc2` binary is started once against such a disposable database.

## 13. Configuration and CLI

| Setting | Default | Meaning |
|---|---|---|
| `MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE` / `--schema-auto-migrate` | `true` | apply pending schema migrations (and adoption) of the owned schemas at startup |
| `MAGNETICO_WEB_SCHEMA_AUTO_MIGRATE` / `--schema-auto-migrate` (YAML `web.schemaAutoMigrate`) | `true` | same for `magnetico_web` |
| `MAGNETICO_{INGEST,WEB}_SCHEMA_MIGRATE_LOCK_TIMEOUT` | `5s` | `lock_timeout` per migration transaction |
| `MAGNETICO_{INGEST,WEB}_SCHEMA_MIGRATE_WAIT` | `10m` | maximum wait for `SchemaMigrate` before exiting non-zero |

With automatic schema migration off, a service with pending migrations, or with adoption pending, exits non-zero with
the manual command (§5). A separate migration DSN for services is not added (D6). Restricted roles use the manual
mode:

1. run `migrate schema up` with the owning role;
2. start the services with `…_SCHEMA_AUTO_MIGRATE=false`.

Before applying, the runner checks `has_schema_privilege(current_user, schema, 'CREATE')` and ownership of the
relations a migration alters. Without them it fails before any write, naming the manual mode.

New commands, under `magnetico migrate schema` (same DSN flags and environment as the other `migrate` commands; the
existing `schema-init`, `*-schema-init` and legacy data migration commands keep their names and semantics):

- `magnetico migrate schema status [--schema S|all] [--json]` lists per schema the applied (with `adopted`),
  pending, unknown and mismatched migrations. It is read-only and exits 0 only when every present schema is up to
  date.
- `magnetico migrate schema up [--schema S|all] [--dry-run] [--wait D]` uses the same runner as the services.
  `--dry-run` prints the plan (adoption, ids, descriptions) and writes nothing. `magnetico_stats` is skipped when
  absent.
- `magnetico migrate schema down …` is described in §12.

## 14. Logging

Ingest and the CLI print plain lines. Web uses its `slog` logger with the same message text. The SQL is ours, and
neither data values nor DSNs are logged.

```
schema migration magnetico_web: 2 pending (latest applied 2026_11_28_161112__rc2_baseline)
schema migration magnetico_web: applying 2026_12_05_120000__add_crawler_telemetry
schema migration magnetico_web: [ok] 2026_12_05_120000__add_crawler_telemetry (132 ms)
schema migration magnetico_web: up to date (2 migrations)
schema migration magneticod: adopting the existing 0.8.0-rc2 schema as 2026_11_28_161112__rc2_baseline (structure verified)
schema migration magneticod: waiting for the schema migration lock (held by pid 4711, application magnetico-ingest)
schema migration magneticod: a legacy data migration operation is running on this database; the schema migration is postponed
schema migration magnetico_ingest: [failed] 2026_12_10_101500__add_column_x after 5004 ms: SQLSTATE 55P03 lock timeout (retried 3 times); nothing was recorded
schema migration magnetico_ingest: [unknown] 2026_12_10_101500__add_column_x: the connection failed during COMMIT; the outcome is reconciled from history at the next run
schema migration magnetico_stats: unknown migration 2027_01_10_090000__x in history (written by a newer release); statistics disabled
schema rollback magnetico_stats: [ok] 2026_12_05_120000__add_crawler_telemetry (41 ms; dropped every crawler telemetry sample and aggregate)
```

## 15. Validation plan

All on disposable PostgreSQL 17 with representative fixtures; no production-sized rehearsal.

| Scenario | Test |
|---|---|
| Fresh installation | Schema initialisation commands, then ingest and web started in-process. Every history is complete, and the catalogs equal the drift oracle (§4). |
| RC2 adoption and upgrade | A fixture built with the frozen RC2 baseline DDL and filled with real-shaped rows in every schema: torrents with blobs (`dev seed-torrents`), users, invitations, sessions, API and RSS tokens, crawlers, queue and quarantine rows, statistics buckets and snapshots, and a legacy migration run with errors. The new code starts with a synthetic later migration per schema. Per-table row counts and ordered content digests match before and after, and history shows `adopted = true` baselines. |
| Verify-only | Automatic schema migration off with an RC2 schema: no write, actionable diagnostic, exit non-zero (statistics: disabled). |
| Repeated startup | A second start writes nothing: history and `pg_stat_user_tables` counters for `schema_migrations` are unchanged, and the log says "up to date". |
| Concurrent attempts | N goroutines and two processes run `Run` at once while a hook pauses the first migration. Exactly one applies each migration; the others wait, then report up to date. Deterministic (barrier, no sleeps). |
| Lock release | §7 tests: every exit path, `pg_locks` checked from another session. |
| Interrupted / failed migration | A failing synthetic migration is rolled back, not recorded, and the process exits non-zero; with the list fixed, the next run applies it. `pg_terminate_backend` mid-transaction: nothing recorded, lock released, re-run succeeds. |
| Ambiguous COMMIT | §8 proxy test, both cut points, for a forward and a rollback step. |
| Legacy coordination | A schema migration of `magneticod` while `verify-content` holds `MigrationRun`: postponed, nothing written. `verify-content` started during a schema migration: refused with the extended message. Interrupted import → `migrate schema up` → resume → `verify-content` passes. |
| Read-only commands | §9: every read-only command against pending, adoption-pending and unknown histories writes nothing. |
| Validation consumers | No call site of an exact verifier remains (repository test). Ingest writer and web reader accept a migrated statistics schema; web picks up statistics after ingest's migration without a restart. |
| Unknown / newer history | An extra id in history → `ErrUnknownMigration`: non-zero exit (mandatory), or statistics disabled. A changed checksum → `ErrChecksumMismatch`. |
| Skipping versions | Lists v1..v3 with the database at v1 → v2 and v3 applied in order in one start. Out-of-order pending → refused. |
| Restricted roles, manual mode | A runtime role without `CREATE`: with automatic migration on, an early privilege error; with it off, `ErrPending`. After `migrate schema up` as the owner, the services start with the restricted role. |
| Web-first and ingest-first | CLI end-to-end with two builds: the normal binary and one built with a test-only tag that adds a synthetic `magneticod` and `magnetico_web` migration. In both orders the web restart-loops at most until ingest has migrated, then both run, and the data digests are unchanged. |
| Rollback | §12 tests. |
| Immutability | Checksum pinning, append-only `checksums.txt` against the merge target, closed-logic check, platform-independent file names, and a frozen baseline that matches the pinned RC2 catalog. |

Plus unit tests of identifier validation, history comparison and event logging, and the advisory registry check for
`SchemaMigrate`.

## 16. Decisions

| # | Question | Decision |
|---|---|---|
| D1 | History table per schema or one central table? | **Approved:** per schema. |
| D2 | Existing version markers? | **Approved:** kept as schema-generation markers, not as the authoritative history. |
| D3 | Non-transactional migrations? | **Approved:** transactional only for now. |
| D4 | `lock_timeout` and retries | **Approved:** 5 s, 3 retries with jitter. |
| D5 | Web when `magneticod` is behind | **Approved:** exit non-zero; the restart policy retries. |
| D6 | Separate migration DSN for services | **Approved:** not now; manual mode covers restricted roles. |
| D7 | Statistics migration failure | **Approved:** statistics disabled, ingestion continues. |
| D8 | Legacy migration commands migrate `magnetico_migration` | **Approved with restrictions:** mutating commands only, under `MigrationRun`; read-only commands never migrate (§9). |
| D9 | Normative texts | **Approved:** amend the specs and `AGENTS.md` to distinguish explicit versioned upgrades from automatic schema repair and legacy data migration (§17). |
| D10 | Rollback to RC2: may `migrate schema down --drop-history` drop `schema_migrations` when only the baseline remains, after the frozen RC2 verifier passes in the same transaction? Without it, an RC2 binary can never start on a schema that 0.8.x has adopted. | Recommended: yes, as specified in §12. |
| D11 | Should `migrate schema down` refuse while other client backends are connected (override `--allow-other-sessions`)? | Recommended: yes; a restarting newer service would otherwise re-apply the migration. |
| D12 | Checksum = SHA-256 of the migration's source file, made safe for procedural logic by the closed-logic check (§3)? The alternative, hashing only the declared SQL, cannot see procedural changes. | Recommended: the source file. |

## 17. Documents to change with the implementation (D9)

- `docs/specs/postgresql-persistence-v2.md` §2 ("expected schema version … fail fast") and §6 ("no implicit legacy
  migrations or production-altering data conversion on startup"): keep the legacy prohibition, allow versioned 0.8.0
  schema migrations, and define history status as the startup check.
- `docs/specs/statistics-v1.md` and `AGENTS.md` ("Schemas are never repaired … `magnetico_stats` … never altered
  automatically"): schemas are never repaired and never downgraded automatically; they are upgraded only by versioned
  schema migrations. Legacy data migration stays explicit and offline.
- `docs/specs/web-v1.md` startup checks (§2.6 / §12): history status instead of exact structure.
- Operator documents:
  - `UPGRADE.md`: RC2 → RC3 is pull and restart with nothing manual; the restricted-role path; rollback.
  - `docs/container.md`: restart policy and opt-out.
  - `docs/web-deployment.md`.
  - `docs/crawler.md`: the ingest section.
  - `docs/operator-statistics.md`: the *pending* state.
  - `docs/testing.md`: the new test classes.
  - `docs/migration_0.8.0.md`: the terminology of §2 and the run-lock interaction.
  - `docs/projects_differences.md` (table, rationale and diagrams): 0.8.0 gains automatic **versioned** schema
    migrations, distinct from the removed `tgragnato` startup migrations.

## 18. Implementation steps (one PR, separate commits)

1. `internal/schemamig`: interface, `Def`/`SQL`/`Irreversible`, identifiers, source-file checksums, history, lock
   connection, runner, status, rollback, events. Unit and PostgreSQL tests with synthetic sets: concurrency, failure,
   unknown history, out-of-order, lock timeout, lock release, ambiguous COMMIT.
2. Frozen RC2 baselines (generation script, pinned catalogs and digests), frozen adoption verifiers, drift oracles,
   `checksums.txt` and the repository checks (closed logic, file names, append-only list in CI).
3. Lock coordination: the `SchemaMigrate` key, `MigrationRun` try-lock for `magneticod`/`magnetico_migration`,
   `UsersMigration` inside `magnetico_web` transactions, extended busy messages.
4. Replacement of every validation consumer (§10), including the statistics writer and reader states.
5. Startup integration: ingest (three schemas, statistics degradation), web (own schema, dependency, statistics
   *pending*), legacy migration commands (mutating vs read-only, §9), operator CLIs (check only).
6. `migrate schema status|up|down`, settings, privilege checks.
7. End-to-end tests: RC2 fixture, both container orders, multiple ingest instances, rollback with the previous
   version.
8. Documentation and the approved spec and `AGENTS.md` amendments.

No RC3 tag until the owner has reviewed the result. The telemetry schema (#72) then becomes the first real schema
migration.
