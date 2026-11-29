# Task 10 — automatic versioned schema migrations: implementation and validation report

**Issue:** #73 (release blocker for RC3). **Plan:** [revision 3](10-automatic-schema-migrations-plan.md), approved by the
owner with decisions D1–D14. **Branch:** `feat/schema-migrations`, based on `master` at `59e1905e` (after PR #75).
**State:** implemented and validated on disposable databases; awaiting the owner's review. No RC3 tag, no image, nothing
published, no production or `rc0-*` system touched. #72 not started.

## 1. What was built

| Plan step | Result |
|---|---|
| 1. `internal/schemamig` | `Def`/`SQL`/`Irreversible`/`Func`, identifier grammar, per-schema sets validated against their embedded source files, SHA-256 source checksums (CRLF → LF), the global registry (ids unique across schemas, D14), per-schema `schema_migrations` history, read-only status, the runner (dedicated lock connection with TCP keepalives, bounded `SchemaMigrate` polling that names the holder, `MigrationRun` try-lock, creation, adoption, one transaction per migration with the history row first, lock-timeout retries, `[ok]` only after `COMMIT`, `[unknown]`/`ErrCommitOutcomeUnknown` for a lost `COMMIT`), single-migration rollback (D13), history removal (D10), dry runs, the other-sessions safeguard (D11). New advisory key `SchemaMigrate`. |
| 2. Frozen RC2 baselines | One migrations package per schema whose first migration is that schema's 0.8.0-rc2 baseline: literal, fully expanded DDL rendered once by the committed `rc2gen` generators (all 506 columns of the 11 `magnetico_stats` tables, the `magnetico_web` tracker seed). Rendered again in a worktree of the `0.8.0-rc2` tag (`e73dfb3f`) they produced **byte-identical** files. Pinned RC2 catalog snapshots and DDL digests; frozen adoption verifiers (copies of the RC2 verifiers with literal expectations, structure only); `checksums.txt` per package; `.gitattributes` `eol=lf`; repository checks (closed logic via `go/types`, platform-independent file names, no exact verifier in production code); the append-only CI script. The generators were removed again once the DDL they read was retired (they stay in the step-2 commit). |
| 3. Lock coordination | `SchemaMigrate` around every schema migration, rollback and initialisation; `MigrationRun` try-locked for `magneticod`/`magnetico_migration` writes, or the legacy command's own run-lock connection (one holder throughout); `UsersMigration` and `WebSchemaInit` inside every `magnetico_web` transaction; the legacy "lock busy" message names a schema migration. |
| 4. Every validation consumer | `persistence.CheckSchema` (legacy guard, `pg_trgm`, the three secondary indexes, history status), `pgqueue.CheckSchema`, `webschema.Check`/`CheckIn` (with `SELECT` on `schema_migrations` in the privilege check), the statistics writer (`opstats.CheckSchema`) and reader (new state *pending*), the operational schema (`state.MigrateOperationalSchema`, history-aware `InspectOperationalSchema`/`Load`/cleanup). The old exact verifiers survive only as the frozen adoption copies and as test oracles. |
| 5. Startup integration | ingest: incomplete-import refusal, then `magneticod` and `magnetico_ingest` (mandatory), then `magnetico_stats` (optional: a failure disables statistics, D7), all with the store DSN; web: `magnetico_web`, then the `magneticod` check with a hint that names ingest (D5); the legacy commands that write their state migrate `magnetico_migration` under their lock; read-only commands never write; the operator CLIs only check. |
| 6. CLI and settings | `migrate schema status [--schema] [--json]`, `up [--schema] [--dry-run] [--wait]`, `down <migration-id> [--dry-run] [--allow-other-sessions]`, `down --drop-history --schema S`; `MAGNETICO_{INGEST,WEB}_SCHEMA_AUTO_MIGRATE` (default `true`, flag `--schema-auto-migrate=false`, YAML `web.schemaAutoMigrate`), `…_SCHEMA_MIGRATE_LOCK_TIMEOUT` (`5s`), `…_SCHEMA_MIGRATE_WAIT` (`10m`); the privilege check before any write; the `*-schema-init` commands run through the runner and print its lines. |
| 7. End-to-end tests | `internal/e2e/cli/schema_migrations_test.go` with "the next release" built with the test-only tag `schemamig_synthetic` (one additive migration per schema, ignored by every build without the tag); the CI steps `migration-checksums` and `schema-migrations-pg16`. |
| 8. Documentation | `UPGRADE.md` (upgrade, restricted roles, rollback, return to RC2), `docs/container.md`, `docs/web-deployment.md` (grants), `docs/crawler.md`, `docs/operator-statistics.md` (*pending*), `docs/testing.md`, `docs/release-engineering.md`, `docs/migration_0.8.0.md` (terminology, run lock), `docs/projects_differences.md` (table, section, diagram, date), and the approved amendments (D9) of `docs/specs/postgresql-persistence-v2.md` §2/§6, `docs/specs/statistics-v1.md`, `docs/specs/web-v1.md` §2.6/§2.7/§5.5 and `AGENTS.md`. |

## 2. Rulings (deviations from or decisions beyond the plan text)

Each is recorded with what it costs if it is wrong. The two marked **owner** need a decision.

1. **Lock order for services** — services and `migrate schema` take `SchemaMigrate` first and only then *try*
   `MigrationRun` (never waiting). Taking `MigrationRun` first, as §6 says, made concurrent runners (two ingest instances,
   concurrent `schema-init`) mistake each other's `MigrationRun` for a legacy operation and fail (found by
   `TestInitSchemaConcurrentInvocations`). No cycle is possible because the inner acquisition never waits; legacy commands
   keep `MigrationRun` → `SchemaMigrate`. *Cost if wrong:* none found.
2. **`MigrationRun` only when a write is needed** — an up-to-date `magneticod` does not need it, so a service restarting
   during a long `verify-content` does not fail. *Cost:* none for safety (re-classified under the locks).
3. **One structural invariant kept at startup** — `persistence.CheckSchema` still requires the three secondary indexes by
   name for a schema with history: the application's queries depend on them, and their absence means an import with
   deferred indexes is in progress (found by `TestVerifySchemaDeferredResumeWindow`). *Cost:* a future migration that
   renames one updates that list.
4. **Adoption candidates keep the RC2 refusals** — a schema without history that is not exactly RC2 is refused with the
   same typed errors and findings as in RC2 (`ErrUnsupportedSchema`, `ErrWebSchemaUnsupported`, `SchemaInvalidError`), read-only,
   before the runner runs; with history, only the history is compared. Tests that tampered a schema created by this
   release now tamper an RC2-shaped schema (history dropped); a tamper of a migrated schema is no longer detected at
   startup, by design (§10).
5. **Frozen verifiers check structure only** — never role privileges (those stay a runtime check). The RC2
   `magnetico_ingest` verifier never inventoried relations; the frozen copy keeps that, so adoption accepts what RC2
   accepted.
6. **`Func` is a fourth frozen helper** — `Def.Up`/`Down` are a `Step` built by `SQL`, `Irreversible` or `Func`
   (procedural logic in the same file); Go cannot otherwise tell an irreversible step apart. The closed-logic check allows
   exactly these four.
7. **Tracker seed** — the baseline expands it (as §4 says); `web-schema-init` reports `seeded 12` when the baseline created
   the schema, and keeps its conditional seed step for existing schemas.
8. **`schema-init` on an existing schema** brings it up to date (adoption, pending migrations): these are explicit
   owner-role commands, and the migrator's fresh-target creation of `magnetico_migration` goes through the runner too.
9. **A `COMMIT` answered by the server with an error** is a definite rollback (`[failed]`); only a transport failure is
   `[unknown]`.
10. **Error text** — schemamig's typed errors are the only error texts the CLI and services print verbatim (identifiers,
    SQLSTATE and server message, fixed text); other errors show their class only, as before.
11. **An import interrupted under 0.8.0-rc2 with deferred indexes** cannot adopt `magneticod` (the exact RC2 check needs
    the indexes); the operator finishes it with RC2 first (documented in `UPGRADE.md`). Non-deferred interrupted imports
    adopt and resume normally (tested).
12. **Test-only synthetic migrations instead of a second code base** — the end-to-end tests build "the next release" with
    the tag `schemamig_synthetic`; `go:embed` ignores build constraints, so `NewSet` ignores an unregistered file that
    starts with `//go:build` and the repository check allows only that tag. A test proves untagged builds contain none.
13. **CI** — `ci.yaml` now has two database services (`postgres` 17, `postgres16` 16); the workflow invariant that
    allowed exactly one was extended. `schema-migrations-pg16` runs after the lighter checks and before `migration-e2e`
    and `race`, so the heavy suites still never share the agent. The PostgreSQL 16 image is pinned by tag like the 17
    service (the plan said "by digest like the PostgreSQL 17 service"; the 17 service is not digest-pinned).
14. **Owner — the statistics privacy rule.** `AGENTS.md` and `statistics-v1` say `magnetico_stats` has no `bytea` or
    `text` column; the approved per-schema history (D1) puts `schema_migrations` (ids, checksums, versions) there. The
    test now exempts exactly that table with its pinned columns, and the rule's wording was amended under D9. *If not
    acceptable:* the statistics history needs another encoding or location.
15. **Owner — the forensic export header.** §9 asks the export to report pending `magnetico_migration` migrations in its
    header; the export format is normative in `legacy-torrent-forensics-cleanup-v1`, which D9 does not cover, so the
    header is unchanged. With no `magnetico_migration` migration beyond the baseline nothing can be pending yet.
16. **Commit granularity** — steps 3–6 share one commit: the call-site replacement, startup integration and settings are
    interdependent (the services' wiring needs the settings), and splitting them would leave non-working intermediate
    commits.

## 3. Validation

All on disposable databases (`postgres:17-alpine` and `postgres:16-alpine` containers on loopback, trust
authentication). Representative fixtures; no production-sized rehearsal (none was required).

**Commands** (PostgreSQL 17 at `127.0.0.1:55473`, PostgreSQL 16 at `127.0.0.1:55416`, both `-alpine` images):

```sh
export MAGNETICO_TEST_REQUIRE_POSTGRES=1
MAGNETICO_TEST_POSTGRES_DSN=postgres://postgres@127.0.0.1:55473/postgres?sslmode=disable \
  go test -p 3 -count=1 -timeout 25m -json ./... > full17.json
go run ./ci/skipcensus --allow ci/skip-allowlist.txt < full17.json
# the schema-migrations-pg16 CI step, locally
MAGNETICO_TEST_POSTGRES_DSN=postgres://postgres@127.0.0.1:55416/postgres?sslmode=disable go test -p 3 -count=1 \
  ./internal/schemamig/... ./persistence/migrations ./internal/ingest/pgqueue/migrations ./internal/opstats/migrations \
  ./internal/web/webschema/migrations ./internal/migration/state/migrations
MAGNETICO_TEST_POSTGRES_DSN=…55416… go test -p 3 -count=1 -run '^(TestRC2DatabaseUpgradesWithEveryRowKept|TestContainerUpgradeOrdersConverge|TestSchemaMigrationCLI|TestRollbackLetsThePreviousVersionStart|TestVerifyOnlyAndRestrictedRoles|TestReadOnlyCommandsWriteNothing)$' ./internal/e2e/cli
golangci-lint fmt --diff ./... && golangci-lint run ./...
go vet ./... && go vet -tags loadtest,diag ./... && go vet -tags schemamig_synthetic ./internal/... ./persistence/...
```

**Results**

| Run | Result |
|---|---|
| Full suite, PostgreSQL 17, `-p 3` | 3698 passed, 0 failed, 28 skipped (all on the allow-list), `go test` exit 0 |
| `schema-migrations-pg16` unit set, PostgreSQL 16 | 87 passed, 0 failed, 0 skipped |
| `schema-migrations-pg16` end-to-end set, PostgreSQL 16 | 12 passed (6 tests and their subtests), 0 failed, 0 skipped |
| `golangci-lint fmt --diff`, `golangci-lint run` | 0 issues |
| `go vet` (default, `loadtest,diag`, `schemamig_synthetic`) | clean |

The first full run found two real defects, both fixed with a test before the commits: concurrent runners failing on each
other's `MigrationRun` (ruling 1) and advisory-lock holder queries not filtered by database (the "held by …" diagnostic
could name a session in another database; two lock tests counted other packages' locks).

**Validation matrix (plan §15)**

| Scenario | Evidence |
|---|---|
| Fresh installation | `TestCreateAppliesBaselineAndEveryMigration`, `TestInitSchemaRecordsTheHistory`, `TestInitFreshCreatesVerifiedSchemaAndSeed`, the `*-schema-init` binary tests; every baseline alone equals its pinned RC2 catalog on 17 and 16 (`TestBaselineEqualsTheRC2Catalog`) and the living definitions equal the migrations (`TestLivingDefinitionsMatchTheMigrations`, `TestMigrationsProduceTheExpectedStructure*`) |
| RC2 adoption and upgrade, 17 and 16 | `TestRC2DatabaseUpgradesWithEveryRowKept`: every schema built exactly as RC2 (frozen baselines, no history) with torrents and a blob, users, an invitation, a session, API and RSS tokens, a crawler, a queued and a quarantined record, statistics buckets and crawler activity, a completed legacy run with an error; the next release's ingest, web and `migrate schema up` adopt and migrate; per-table row counts and ordered digests over the RC2 columns are unchanged; every history is `<baseline> adopted,<synthetic>` |
| Verify-only | `TestVerifyOnlyNeverWrites`, `TestVerifyOnlyAndRestrictedRoles` (ingest exits 1 naming `migrate schema up --schema magneticod`; nothing written) |
| Repeated startup | `TestRepeatedRunWritesNothing`; the second ingest start in the RC2 test logs `up to date` and no `[ok]` |
| Concurrent attempts | `TestConcurrentRunsApplyEachMigrationOnce` (6 runners, a barrier inside the first migration), `TestConcurrentRunsOfARunLockedSchemaAllSucceed`, `TestInitSchemaConcurrentInvocations`, `TestConcurrentInitsCreateOnce`, `TestConcurrentIngestInstancesMigrateOnce` (two processes) |
| Lock release | `TestLockIsReleasedOnEveryPath`: success, failure, panic in `Up`, cancellation while waiting / during / after a migration, `pg_terminate_backend`; `pg_locks` and `pg_stat_activity` checked from another session, a new run acquires at once |
| Interrupted / failed migration | `TestFailedMigrationIsRolledBackAndNotRecorded`, the terminated-session path above |
| Ambiguous COMMIT | `TestAmbiguousCommitOfAMigrationIsReconciledFromHistory`, `TestAmbiguousCommitOfARollbackConverges` (TCP proxy, both cut points) |
| Legacy coordination | `TestRunLockedSchemaIsPostponedWhileALegacyOperationRuns`, `TestRunLockConnectionIsUsedAndKept` (one `MigrationRun` holder, the migration on the legacy backend), `TestSchemaMigrationIsPostponedByALegacyOperation` (binary; `verify-decode` names the schema migration), `TestInterruptedImportResumesAcrossASchemaMigration` (interrupt, `migrate schema up`, the older binary refused, resume with the next release applies the `magnetico_migration` migration under its lock, `verify-content` passes) |
| Read-only commands | `TestReadOnlyCommandsWriteNothing`: `schema status` (text, JSON), `schema up --dry-run`, `schema down … --dry-run`, `down --drop-history --dry-run`, the `cleanup` preview and `errors export` against adoption-pending, pending and unknown histories; digests, histories and relation counts unchanged. `users --dry-run`/`verify` read the history inside their read-only transaction (`webschema.CheckIn`) and keep their own tests |
| Validation consumers | `TestProductionCodeCallsNoExactVerifier`; the writer and reader on migrated schemas (`internal/ingest/stats`, `internal/web/admin/stats`); `TestStatisticsPendingUntilIngestMigratesThemWithoutARestart` |
| Unknown / newer history, checksum | `TestHistoryRefusals`, `TestCheckSchemaComparesTheHistoryOnly`, the container-order test (the previous web refuses a newer `magneticod`) |
| Skipping versions | `TestSkippedVersionsApplyInOrderInOneRun`; out of order refused |
| Restricted roles, manual mode | `TestVerifyOnlyAndRestrictedRoles` (restricted web role: early privilege error naming `migrate schema up`; after the owner's `migrate schema up` it starts with automatic migration off), `TestDocumentedMinimumGrantsSuffice` |
| Web-first and ingest-first | `TestContainerUpgradeOrdersConverge` (web first from RC2, ingest first and web first for a later release) |
| Rollback, 17 and 16 | `internal/schemamig/rollback_test.go`, `TestSchemaMigrationCLI`, `TestRollbackLetsThePreviousVersionStart` |
| Identifiers | `TestRegistryResolvesOwnersAndRefusesDuplicates`, `TestIdentifiersAreUniqueAcrossAllSchemas` |
| Immutability | `TestSetIsValidAndPinned` (checksums), `TestBaselineDDLDigestIsPinned`, `TestMigrationFilesReferOnlyToThemselves`, `TestMigrationFilesBuildOnEveryPlatform`, `ci/migration-checksums.sh` (proven to fail on a changed line) |

**The real 0.8.0-rc2 binary** (built from `e73dfb3f`), on PostgreSQL 17 and on PostgreSQL 16, each on a fresh disposable
database: RC2 initialised all four schemas and its ingest and web started; this release's ingest and web adopted them
(`adopting the existing 0.8.0-rc2 schema … (structure verified)`); the RC2 web then refused the adopted schemas (`unexpected
table magneticod.schema_migrations`, exit 1), as §1 predicted; the next release migrated, rolled back each synthetic
migration with one command each, and removed each history; **RC2 ingest and web started again on the restored schemas**;
this release then adopted them once more.

## 4. Open points for the owner

- Rulings 14 and 15 above.
- Restricted runtime roles must be granted `SELECT` on the new `schema_migrations` tables once (`UPGRADE.md`); with
  `ALTER DEFAULT PRIVILEGES` or the default single account nothing is needed.
- The first real application of the mechanism is #72 (crawler telemetry). It is not started.
- RC3 is not tagged.
