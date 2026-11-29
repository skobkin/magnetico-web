# Task 10 — automatic versioned schema migrations: implementation and validation report

**Issue:** #73 (release blocker for RC3). **Plan:** [revision 3](10-automatic-schema-migrations-plan.md), approved by the
owner with decisions D1–D14. **Branch:** `feat/schema-migrations`, based on `master` at `59e1905e` (after PR #75).
**State:** implemented and validated on disposable databases; the owner's review of PR #76 has been applied (§5);
awaiting the owner's re-review. No RC3 tag, no image, nothing published, no production or `rc0-*` system touched. #72 not
started.

## 1. What was built

| Plan step | Result |
|---|---|
| 1. `internal/schemamig` | `Def`/`SQL`/`Irreversible`/`Func`, identifier grammar, per-schema sets validated against their embedded source files, SHA-256 source checksums (CRLF → LF), the global registry (ids unique across schemas, D14), per-schema `schema_migrations` history, read-only status, the runner (dedicated lock connection with TCP keepalives, bounded `SchemaMigrate` polling that names the holder, `MigrationRun` try-lock, creation, adoption, one transaction per migration with the history row first, lock-timeout retries, `[ok]` only after `COMMIT`, `[unknown]`/`ErrCommitOutcomeUnknown` for a lost `COMMIT`), single-migration rollback (D13), history removal (D10), dry runs, the other-sessions safeguard (D11). New advisory key `SchemaMigrate`. |
| 2. Frozen RC2 baselines | One migrations package per schema whose first migration is that schema's 0.8.0-rc2 baseline: literal, fully expanded DDL rendered once by the committed `rc2gen` generators (all 506 columns of the 11 `magnetico_stats` tables, the `magnetico_web` tracker seed). Rendered again in a worktree of the `0.8.0-rc2` tag (`e73dfb3f`) they produced **byte-identical** files. Pinned RC2 catalog snapshots and DDL digests; frozen adoption verifiers (copies of the RC2 verifiers with literal expectations, structure only); `checksums.txt` per package; `.gitattributes` `eol=lf`; repository checks (closed logic via `go/types`, platform-independent file names, no exact verifier in production code); the append-only CI script. The generators were removed again once the DDL they read was retired (they stay in the step-2 commit). |
| 3. Lock coordination | `SchemaMigrate` around every schema migration, rollback and initialisation; `MigrationRun` try-locked for `magneticod`/`magnetico_migration` writes, or the legacy command's own run-lock connection (one holder throughout); `UsersMigration` and `WebSchemaInit` inside every `magnetico_web` transaction; the legacy "lock busy" message names a schema migration. |
| 4. Every validation consumer | `persistence.CheckSchema` (legacy guard, `pg_trgm`, the three secondary indexes, history status), `pgqueue.CheckSchema`, `webschema.Check`/`CheckIn` (with `SELECT` on `schema_migrations` in the privilege check), the statistics writer (`opstats.CheckSchema`) and reader (new state *pending*), the operational schema (`state.MigrateOperationalSchema`, history-aware `InspectOperationalSchema`/`Load`/cleanup). The old exact verifiers survive only as the frozen adoption copies and as test oracles. |
| 5. Startup integration | ingest: incomplete-import refusal, then `magneticod` and `magnetico_ingest` (mandatory), then `magnetico_stats` (optional: a failure disables statistics, D7), all with the store DSN; web: `magnetico_web`, then the `magneticod` check with a hint that names ingest (D5); the legacy commands that write their state migrate `magnetico_migration` under their lock; read-only commands never write; the operator CLIs only check. |
| 6. CLI and settings | `migrate schema status [--schema] [--json]`, `up [--schema] [--dry-run] [--wait]`, `down <migration-id> [--dry-run] [--allow-other-sessions]`, `down --drop-history --schema S`; `MAGNETICO_{INGEST,WEB}_SCHEMA_AUTO_MIGRATE` (default `true`, flag `--schema-auto-migrate=false`, YAML `web.schemaAutoMigrate`), `…_SCHEMA_MIGRATE_LOCK_TIMEOUT` (`5s`), `…_SCHEMA_MIGRATE_WAIT` (`10m`); the privilege check before any write; the `*-schema-init` commands run through the runner and print its lines. |
| 7. End-to-end tests | `internal/e2e/cli/schema_migrations_test.go` with "the next release" built with the test-only tag `schemamig_synthetic` (one additive migration per schema, ignored by every build without the tag); the CI step `migration-checksums` (the tests themselves run in `test`). |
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
5. **Frozen verifiers check structure only** — never role privileges (those stay a runtime check). *Revised in the
   review (§5, item 5):* each frozen verifier now also compares the schema with its frozen RC2 catalog exactly, so
   adoption no longer accepts what RC2 merely failed to check.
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
13. **CI** — *superseded by the owner's review:* PostgreSQL 17 stays the only CI database. The `postgres16` service, its
    readiness step and the `schema-migrations-pg16` step were removed again, and the workflow invariant is back to exactly
    one service. Every schema migration test runs in `test`; `migration-checksums` stays. The PostgreSQL 16 results below
    are the validation completed before the review and are kept as evidence; they are not repeated by CI.
14. **The statistics privacy rule — approved by the owner.** `AGENTS.md` and `statistics-v1` say `magnetico_stats` has
    no `bytea` or `text` column; the approved per-schema history (D1) puts `schema_migrations` (ids, checksums, versions)
    there. The test exempts exactly that table with its pinned columns, and the rule's wording was amended under D9. The
    owner approved this narrowly scoped exception.
15. **The forensic export — decided by the owner.** The export format (`legacy-torrent-forensics-cleanup-v1`) is
    unchanged. `migrate errors export` reports pending `magnetico_migration` schema migrations on stderr instead
    (`ExportResult.PendingSchemaMigrations`); see §5.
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
| Skipping versions | `TestSkippedVersionsApplyInOrderInOneRun`; a gap is refused as an invalid history (`TestHistoryRefusals`, `TestInvalidHistoryIsRefusedByEveryCommand`) |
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

- Restricted runtime roles must be granted `SELECT` on the new `schema_migrations` tables once (`UPGRADE.md`); with
  `ALTER DEFAULT PRIVILEGES` or the default single account nothing is needed.
- The first real application of the mechanism is #72 (crawler telemetry). It is not started.
- RC3 is not tagged.

## 5. Review follow-ups (PR #76)

The owner accepted the implementation and the lock-order deviation (ruling 1), approved the statistics privacy exception
(ruling 14), decided the forensic export question (ruling 15) and asked for one CI simplification and six corrections.
Each correction has a test that failed before the fix.

| Item | Change | Tests (failed first) |
|---|---|---|
| CI | PostgreSQL 17 is the only CI database again (ruling 13); `migration-checksums` kept. | `internal/repocheck` invariants |
| Export | `migrate errors export` prints the pending `magnetico_migration` schema migrations on stderr; the export file, its header and stdout are unchanged, and the export applies nothing. | `TestInterruptedImportResumesAcrossASchemaMigration` (the export between the interruption and the resume) |
| 1. Incomplete-import race | `Options.RunLockedCheck` runs on the lock connection right after the runner took `MigrationRun`, before the first write to a run-locked schema. ingest passes `pgqueue.CheckImportComplete`, so an import that starts between ingest's unlocked check and the lock is still seen and `magneticod` is not changed. The manual `migrate schema up` and `schema-init` set no check: an explicit upgrade between an interrupted import and its resume stays possible. | `TestRunLockedCheckRunsUnderMigrationRunBeforeAnyWrite`, `TestImportStartedAfterTheFirstCheckStopsTheSchemaMigration`; `TestInterruptedImportResumesAcrossASchemaMigration` still passes |
| 2. Invalid history | A history table that exists but is empty, lacks the baseline, or is not a prefix of the binary's list (a gap) is `StateRefused` with the new `ErrInvalidHistory` (it replaces `ErrOutOfOrder`; `status --json` reports `missing` instead of `out_of_order`). Before, an empty history listed the baseline as pending and the runner ran it against the existing schema. `apply` refuses the baseline outright. Rollback and history removal now refuse every refused state (before: rollback ignored a gap or a guard refusal, history removal a gap or the generation marker). | `TestInvalidHistoryIsRefusedByEveryCommand` (status, up, up with create, rollback and its dry run, history removal and its dry run; nothing written), `TestDropHistoryRefusesAWrongGenerationMarker`, `TestApplyRefusesTheBaseline` |
| 3. Borrowed lock connection | On a legacy command's run-lock connection, `release` checks each unlock (an error or `false` is reported) and then that the connection still holds `MigrationRun`; any failure is a `LockLostError` (`ErrLockLost`), joined to the run's own error and returned. `RunLock.With` marks the lock lost on that error, so the legacy command aborts. On success the caller keeps `MigrationRun`. An owned connection is closed, which ends its session and every lock, so its unlock failures stay harmless. | `TestBorrowedRunLockConnectionFailuresAreReturned` (`SchemaMigrate` lost during the run, `MigrationRun` lost during the run, the connection cut by a proxy at the unlock), `TestOperationalSchemaStepAbortsOnLockLoss` (success keeps `MigrationRun`; a lost `MigrationRun` or a terminated connection fails the step and marks the lock lost) |
| 4. One creation mechanism | `state.InitRun` executes no DDL. It checks that `magnetico_migration` is up to date with this binary's migrations (history only) and refuses otherwise; only the runner creates the schema (`MigrateOperationalSchema` with create). The v1 DDL is now a test fixture (`v1_fixture_test.go`); the v1 → v2 compatibility upgrade (`EnsureOperationalSchema`) is unchanged. Tests that call `InitRun` create the schema first (`statetest.InitOperationalSchema`). | `TestInitRunExecutesNoSchemaDDL` (absent schema refused and not created; an index removed after creation stays removed; a schema without history refused) |
| 5. Strict RC2 adoption | `schemamig.VerifyStructure` compares the schema, in the adoption or history-removal transaction, with the frozen RC2 catalog that the baseline test already pins: every relation, column (position, type, nullability, identity, default, collation), constraint, index (with validity), trigger, function and sequence, and nothing else. It is part of every frozen verifier (all five schemas), so it runs at adoption and in both checks of the history removal, never at the normal start of a schema with history. It ignores row data, comments, storage parameters and the schema `pg_trgm` was installed in. The catalog queries moved from the test-only `schemacatalog` into `schemamig`, so the runtime and the pinned snapshots use the same queries. In adoption mode the history table must not exist (the ingest verifier accepted it before). | `TestFrozenVerifierIsStrict` in each of the five migrations packages |
| 5a. Trigger enablement (second review) | `VerifyStructure` also requires every trigger on a table of the schema to be in the default enablement state `O`, internal foreign-key enforcement triggers included: a disabled (`D`), replica-only (`R`) or always (`A`) trigger is refused, named with its constraint. `pg_get_triggerdef()` shows no enablement and the snapshot leaves internal triggers out, so this is a separate catalog read; the pinned snapshots, the frozen baseline files and their checksums are unchanged. RC2 created every trigger in state `O`. | `TestFrozenVerifierIsStrict`: a disabled and a replica-only ingest quota trigger; a disabled foreign-key check trigger in `magneticod`, `magnetico_web` and `magnetico_migration`, and a disabled foreign-key action trigger in `magneticod` |
| 6. CLI | `schema up --dry-run` exits 1 when a schema is refused; `schema up --schema S` on an absent schema fails with its initialisation command (a bulk `up` still skips absent schemas, now naming the command); `schema status` prints the adoption-pending state once and then only the next step. | `TestSchemaUpDiagnostics` |

**What the old frozen verifiers accepted** (the strictness tests run with the structural comparison disabled):

| Schema | Accepted before |
|---|---|
| every schema with triggers or foreign keys | a disabled or replica-only trigger, internal foreign-key triggers included (also missed by the first strict comparison) |
| `magnetico_ingest` | a missing queue or quarantine table, a missing or changed quota trigger or trigger function, a missing usage check, a missing truncate guard, an extra trigger, the history table in adoption mode |
| `magneticod` | a dropped check or foreign key, an extra column, a nullable column, a new default, a changed identity, a changed index definition, an extra function or trigger |
| `magnetico_stats` | a dropped check, a dropped default, an extra index, an extra function |
| `magnetico_web` | an extra function or sequence |
| `magnetico_migration` | an extra function or trigger |

All five schemas were created with the same DDL by every 0.8.0 release candidate (no change between `0.8.0-rc0`,
`0.8.0-rc1` and `0.8.0-rc2`), and the fresh `magnetico_migration` path is the exact v1 DDL followed by the v1 → v2 upgrade.
So the strict check refuses no structure that an RC created unchanged. *Cost if wrong:* an RC2 database that an operator
changed by hand (an extra index, for example) is refused at adoption with the differences named, and needs the change
undone first.

**A finding on the way:** the row digests of the catalog snapshots sorted the rows in the database's collation. The
current `postgres:17-alpine` image sorts the `magnetico_web` tracker rows differently from the image the snapshots were
pinned with, so `TestBaselineEqualsTheRC2Catalog` failed there on the unchanged code; CI pulls the same tag. The digest now
sorts bytewise (`COLLATE "C"`), which reproduces the pinned values on every collation. Row digests are test-only;
adoption never compares data.

**Validation of the follow-ups** (disposable `postgres:17-alpine` 17.12 and `postgres:16-alpine` 16.16 on loopback, trust
authentication; the CI commands of `test` and `race` in their push/tag form, so the migration end-to-end tests included):

| Run | Result |
|---|---|
| Full suite, PostgreSQL 17, `-p 3 -count=1` (`ci/go-test.sh test`) | 3720 passed, 0 failed, 28 skipped (all on the allow-list), `go test` exit 0 |
| Full suite with `-race`, PostgreSQL 17 (`ci/go-test.sh race`) | 3720 passed, 0 failed, 28 skipped (all on the allow-list), `go test` exit 0 |
| Schema migration packages, `internal/migration/state` and `internal/ingest/server`, PostgreSQL 16 (local, not CI) | 263 passed, 0 failed, 0 skipped |
| The RC2 adoption, upgrade, container-order, CLI, diagnostics, rollback, verify-only, read-only, interrupted-import, concurrent-ingest and legacy-postponement end-to-end tests, PostgreSQL 16 (local, not CI) | 16 passed, 0 failed, 0 skipped |
| `golangci-lint fmt --diff`, `golangci-lint run` | 0 issues |
| `go vet` (default, `loadtest,diag`, `schemamig_synthetic`) | clean |
| Every intermediate commit | builds and vets |

**Validation of the trigger-enablement check** (second review; disposable `postgres:17-alpine`): the new cases failed
before the change in all four schemas with triggers or foreign keys; after it, the five migrations packages,
`internal/schemamig`, `persistence`, `internal/ingest`, `internal/opstats`, `internal/web`, `internal/migration/state`,
`internal/migration/forensics`, `internal/app` and `internal/repocheck` pass, as do the ten schema migration end-to-end tests
(RC2 upgrade, container orders, concurrent ingest, CLI, rollback with the return to RC2, verify-only, legacy postponement,
interrupted import, read-only commands, diagnostics); `golangci-lint` 0 issues; `go vet` clean for every tag set.

### 5.1 Third review: code review fixes

The owner accepted the seven fixes of a code review of the branch and asked for regression tests, the
`public.schema_version` false positive, and the removal of test-only exported methods. Each test below failed before its
fix: the production change was reverted for the run, and the test was watched fail.

| Item | Change | Tests (failed first) |
|---|---|---|
| Connection errors are not findings | `schemamig.IsFinding` separates a finding about the schema from a failure to read it (an SQLSTATE, a cancelled or expired context, a connection failure). The status guard, adoption, history removal and the adoption checks of ingest, statistics and web treat only a finding as a refusal; a read failure is an error or a failed step. Before, a reset connection was reported as "not the exact 0.8.0-rc2 structure; it is never repaired automatically" (for ingest: "reinitialise the development schema by hand … `DROP SCHEMA magnetico_ingest CASCADE`"), with the driver's text, client and server address included, as a refusal detail that the CLI logs as controlled text. | `TestIsFindingSeparatesFindingsFromReadFailures`; `TestGuardReadFailureIsAnErrorNotARefusal`, `TestAdoptionReadFailureIsAFailedStepNotAMismatch`, `TestHistoryRemovalReadFailureIsNotAMismatch` (no controlled text and no log line names the address); `TestAdoptionOnACutConnectionIsNotAMismatch` (a real connection cut by the TCP proxy during the verification); `TestAdoptionCheckReadFailureIsAStorageError` in `internal/ingest/pgqueue` and `internal/web/webschema` |
| History order | The history is read in bytewise order (`ORDER BY id COLLATE "C"`), the order of the set. Under a collation that ignores punctuation (glibc's `en_US.UTF-8`) two identifiers with the same timestamp sorted the other way round: the rollback accepted the older one, and the history it left was then refused as invalid for good. | `TestHistoryOrderIsBytewiseUnderAPunctuationIgnoringCollation` (the history column under the ICU collation `und-u-ka-shifted`; the newer migration is the latest, the older one is refused as not the latest) |
| COMMIT outcome | A COMMIT answered with ROLLBACK (`pgx.ErrTxCommitRollback`: the transaction had failed) is a definite failure, not an unknown outcome; a FATAL or PANIC error during COMMIT (the session ended, possibly after a local commit) is an unknown outcome, not a definite failure. | `TestCommitAnsweredWithRollbackIsAFailedStep` (a rollback whose `Down` loses a statement error), `TestFatalErrorDuringCommitIsAnUnknownOutcome` (a deferred constraint trigger ends its own session at COMMIT) |
| The package's own failure texts | "the schema appeared while it was being initialised" and "the history row of … disappeared" reach the operator as they are, not as `*errors.errorString`. | `TestOwnFailureTextsAreShown` (another session creates the schema, or deletes the history row, while the runner waits for the transaction lock) |
| Missing statistics marker | `migrate stats-schema-init` on a `magnetico_stats` with history but without its `stats_version` table reports a missing or unsupported schema; before, the failed marker read aborted the check's transaction and the next query reported a storage error. | `TestInitSchemaRefusesAMissingMarkerTable` |
| CI path filter | The `migration-e2e` path filter includes `internal/schemamig/**`: the legacy migrate commands run on the schema migration runner. | `internal/repocheck` (the filter must include it) |
| Doc comment | `exportOutcomeMessage` has its comment back. | — (no behaviour) |
| `public.schema_version` | The `magneticod` inventory (the startup check and initialisation in `persistence`, and the frozen verifier and guard in `persistence/migrations`) counted a table named `schema_version` in any schema as a magnetico table. A database holding such a table of another tool was therefore not fresh, and its check queried `magneticod.schema_version`, which does not exist: `migrate schema-init` and `migrate schema status` failed with a storage error, and ingest could not start. `schema_version` now counts only inside `magneticod`. Legacy detection is unchanged: no legacy magnetico layout has a `schema_version` table (it records its version in `magneticod.migrations`), and the legacy markers (`files` anywhere, partitioned family tables, `magneticod.torrents` without `file_count`) are untouched. The frozen verifier keeps the RC2 baseline contract, not this bug of the RC2 implementation; the baseline files, their checksums and the pinned catalogs are unchanged. | `TestUnrelatedSchemaVersionTableCoexists` (`persistence`: initialisation and the startup check; a legacy layout next to it is still refused), `TestUnrelatedSchemaVersionTableIsIgnored` (`persistence/migrations`: status, initialisation, history removal and adoption; `public.files` next to it is still refused by the guard) |
| Test-only exported methods | `Set.Through`, `Set.Checksum` and `Registry.Sets` are removed (`AGENTS.md`: production code never exports anything only for tests; `Registry.Sets` had no caller at all). The migration test helpers build the baseline-only set with the exported constructor (`schemacatalog.BaselineSet`: the baseline's identifier, description and statements, and the checksum of its source file), and `CheckChecksums` hashes the source files itself, with the runner's normalisation. The package's own tests read the checksum through a method defined in a test file. | The five migrations packages, `internal/schemamig` (unchanged assertions) |

**Validation** (disposable `postgres:17-alpine` 17.12 on loopback, trust authentication): the affected packages (31:
`internal/schemamig/...`, `persistence/...`, `internal/opstats/...`, `internal/ingest/...`, `internal/web/webschema/...`,
`internal/migration/...`, `internal/pgtest`, `internal/repocheck`, `internal/app`, `internal/schemaset`) pass with
`-p 3 -count=1`; the ten schema migration end-to-end tests pass, and so does the whole end-to-end set (`./internal/e2e/...`, the legacy migrate commands included, exit 0); `golangci-lint fmt --diff` and
`golangci-lint run` report 0 issues; `go vet` is clean for the default, `loadtest,diag` and `schemamig_synthetic` tag sets.

### 5.2 Fourth review: generation-marker read failures

The owner accepted §5.1 and named one remaining classification gap: `Status` turned any error of the generation-marker
query or of reading its rows into a refusal ("the generation marker cannot be read", `ErrGeneration`), a lost connection
and an expired context included. It now returns a failure to read the marker as an error, like the other reads of
`Status`. A marker that is genuinely absent or malformed is still refused: an SQLSTATE of class 42 (its table or column
is missing) or 22, or a value that does not scan as an integer. A missing privilege (42501) still names the privilege.

| Test (failed first) | Covers |
|---|---|
| `TestGenerationMarkerReadFailureIsAnError` | an error, not a refusal: a connection reset by the marker query (`pgtest.FailingTx`); a context that expires while the marker's rows are read (a probe confirmed the failure is in the row read). Still refused as `ErrGeneration`: the marker table dropped, its column renamed, its column of another type |

**Validation** (disposable `postgres:17-alpine` 17.12, local; the full suite is left to CI): `internal/schemamig/...`, the
five migrations packages, `persistence`, `internal/opstats`, `internal/ingest/pgqueue`, `internal/web/webschema`,
`internal/migration/state` and `internal/repocheck` pass; the ten schema migration end-to-end tests pass;
`golangci-lint fmt --diff` and `golangci-lint run` report 0 issues; `go vet` is clean (default and `schemamig_synthetic`).
