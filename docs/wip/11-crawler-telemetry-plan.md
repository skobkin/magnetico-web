# Task 11: crawler telemetry (#72), implementation plan

**Status:** revision 3, **approved by the owner** together with the specification
[`11-crawler-telemetry-spec.md`](11-crawler-telemetry-spec.md) revision 3, and implemented; the report is
[`11-crawler-telemetry-report.md`](11-crawler-telemetry-report.md).

- Revision 1: U1–U8 and U10–U14 are approved, and U9 is approved with corrections.
- Revision 2 applies those corrections (spec §5.2–§5.7, §6.3, §6.7, §6.8, §7.3, §8.4) and the review's other
  requirements. It records the resulting choices R1–R10 with their costs (spec §14.2).
- Revision 2 is accepted, including R1–R4, R6, R9 and R10. Revision 3 applies the owner's final simplifications:
  - R5: an explicit 48 h deduplication guarantee, with no clock window;
  - R7: no `observed_ms` and no retrospective coverage `UPDATE`s;
  - R8: `multi_session` per bucket at each resolution, with conservative suppression;
  - housekeeping uses a transaction-scoped advisory lock per batch;
  - 1 Hz gauges may be `null`;
  - `clock_skew_ms` is signed, with its own `CHECK`.
- The owner approved revision 3 and assigned the implementation (2026-11-29).

**Prerequisite.** #73 is merged (`master` `63b2585c`). Telemetry is the first real migration of `magnetico_stats`.

**Scope rules.**

- One PR, with one commit per step below.
- No unrelated refactoring.
- The delivery protocol, the record format, `magneticod`, `magnetico_ingest`, the existing statistics tables, the
  existing crawler counters and the #70 summary line do not change.
- No production database is used.

**Validation policy (owner, revision 2).**

- PostgreSQL 17 is the only CI database.
- PostgreSQL 16 is validated locally, focused on the telemetry migration: up, down, up, and RC2 adoption followed by
  the migration.
- Routine full-suite and race runs are left to CI and are not duplicated locally. Locally, the focused packages of
  each step and the lint gate run before each push.

## Acceptance criteria (fixed before any measurement)

| # | Criterion | How it is measured |
|---|---|---|
| C1 | Telemetry never changes crawling or delivery | A crawler against a fake ingest whose telemetry endpoint is in each of four modes: OK, `503`, hangs until the timeout, missing (`404`). The throughput of a synthetic DHT feed (results offered → records acknowledged) stays within 5 % of telemetry disabled, over 10 min per mode. With a hanging endpoint, shutdown stays within the documented bound plus 2.5 s |
| C2 | Telemetry never changes ingestion or the ingest statistics | The Task 09A sabotage with the **telemetry** tables locked for 5 min, while 200 records/s are admitted and 4 crawlers report every 15 s. Admission latency and throughput do not differ from the run without telemetry beyond noise, submit and exists never answer `503` because of telemetry, and the statistics flush keeps committing |
| C3 | Bounded crawler cost | Crawler RSS and goroutine count with telemetry on and off differ by a constant at two traffic levels. CPU per report is ≤ 1 ms median |
| C4 | Bounded ingest cost | 50 simulated crawlers at a 15 s interval, through 2 ingest instances. The telemetry transaction p99 is ≤ 50 ms. No submit or exists slot or connection is used. Telemetry never has more than 2 requests inside the authenticator |
| C5 | Deduplication within the 48 h horizon and no fabrication | The property test of spec §12 (≥ 10,000 sequences, every delivery inside the horizon), the documented-limit test for replays after pruning and the concurrent tests (5 sessions through 2 instances → 4 admitted; one report through 2 instances → counted once): exact |
| C6 | Storage matches the estimate | Row width and table sizes after 30 days of minute rows, 365 days of 5-minute rows and 1 year of hourly rows for 1 crawler, against spec §6.6 (±30 %) |
| C7 | Housekeeping is bounded and isolated | Pruning a 1-day backlog for 10 crawlers completes in passes under the 10 s deadline, with the statistics flush blocked and with report transactions holding rows. `EXPLAIN` of the prune is recorded, and a `bucket_start` index is added before publication if a pass misses its deadline |
| C8 | UI | Every chart renders in headless Chrome with gaps, notes, suppressed `multiple_sessions` buckets, stale data and each freshness state (Task 09B method). Telemetry data contains no address, URL or path |

## Steps

### Step 1: wire types and validation (`internal/telemetry`)

- The report structs, the **metric inventory** (one Go slice: key, kind, group, unit, 1 Hz or report-time, optional),
  the strict decoder (unknown fields, duplicate keys, trailing data, non-integers), and `Validate` with every bound of
  spec §3.1, including the 128-bit `sum` check.
- The `build` grammars, shared with the SQL `CHECK`s.
- The saturating-add expression generator (spec §5.7), used by the store's SQL.
- Tests:
  - each bound at its limit and one past it (C − 1, C, C + 1; 2^44 ± 1; `n` limits; `sum` extremes);
  - the inventory and the struct agree;
  - no string field outside `build`, and no maps or slices.

### Step 2: crawler instrumentation

- `dht/mainline`: atomic counters at the existing `stats.Inc…` call sites, messages received and sent, and a locked
  routing-table size accessor.
- `internal/crawler`:
  - `dht_results` in `Offer`;
  - the **disjoint precheck counters** of spec §4.2, with batches, sent, missing, unknown-response, failed,
    cancelled and unsent hashes (the existing counters unchanged);
  - a precheck buffer accessor;
  - the sender's remembered head (id, `EnqueuedAt`), cleared when `Ack` or `Quarantine` removes that id;
  - a delivery-health flag accessor.
- Tests:
  - the precheck conservation identities for successful, failed, cancelled and paused (unsent) batches;
  - the head memory cleared on acknowledgement and on quarantine, `null` when the queue is empty, still valid after a
    long backoff;
  - the summary line byte for byte unchanged;
  - the existing `-race` DHT overflow tests stay green in CI.

### Step 3: crawler collector and reporter (`internal/crawler/telemetry`)

- The sampler goroutine (1 Hz, accumulators capped at 7,200 samples) and the reporter goroutine (ticker; *running* or
  *paused until*; synchronous send, ≤ 10 s; `seq` per transmitted report; pauses per status, `Retry-After` bounded to
  [interval, 15 min]).
- `Shutdown(final)`: cancel, wait, then one final report with a 2 s deadline unless disabled or paused.
- `opflags`: `telemetryInterval` (15 s–15 m, default 60 s) and `telemetryDisabled`. Wiring in `internal/app/crawl.go`.
- Tests:
  - every status path;
  - `seq` unchanged by paused ticks and incremented by failed sends;
  - no overlapping sends;
  - the accumulator cap;
  - shutdown ≤ 2.5 s with a hanging endpoint;
  - disabled sends nothing;
  - log lines carry no token or body.

### Step 4: migration, opstats model and advisory key

- `internal/opstats/migrations/<ts>__add_crawler_telemetry.go`: the six tables of spec §6.2 as frozen literals,
  generated once from the inventory by a test helper. A reversible `Down`, a `DataLoss` text, and the `checksums.txt`
  entry.
- `internal/opstats`:
  - telemetry descriptors as their own **group**;
  - `MissingPrivileges(…, group)`, where existing callers check `GroupStatistics` only;
  - the telemetry group is checked separately (spec §6.8).
- `internal/advisory`: the `TelemetryHousekeeping` key (the registry rule of Task 09A).
- Tests:
  - up, down, up on PostgreSQL 17 (CI), plus the focused local PostgreSQL 16 run;
  - the DDL equals the inventory (columns, types, `CHECK` bounds);
  - the column-type pin;
  - the `CHECK` refusals at C + 1, for misalignment and for `min > max`;
  - the repocheck rules;
  - RC2 adoption followed by this migration;
  - web sees the whole schema `pending` → `up` without a restart (#73 pattern).

### Step 5: ingest endpoint, store and housekeeping (`internal/ingest/telemetry`)

- **Handler** (`internal/ingest/server`):
  - the route;
  - check order: method → 2 slots taken before authentication → authentication → in-process per-crawler bucket
    (burst 8, 16 per minute, LRU map ≤ 4,096) → content type → 16 KiB body → strict decode and validation;
  - the codes of spec §3.2;
  - no change to the submit or exists handlers.
- **Store.** One transaction per report (5 s deadline, `lock_timeout` 2 s) on the 3-connection telemetry pool:
  1. the crawler lock row;
  2. the strictly increasing database receipt time;
  3. the database rate window;
  4. session admission (4 live, 64 retained, refuse at the cap);
  5. the decision table, with the initial-report gap limit (`sent_at` takes no part);
  6. deltas;
  7. `session_id` / `multi_session` per bucket at each resolution;
  8. saturating upserts of the three resolutions;
  9. the latest snapshot from advancing reports only;
  10. the session row and receipt diagnostics.
- **Readiness**: schema up (#73 status, unchanged), the telemetry privilege group, the kill switch and the store
  backoff, independent of the statistics writer's readiness.
- **Recorder attribution (U12)**: telemetry requests change only the authentication counters.
- **Housekeeping**: its own goroutine and timer (10 min ± 1 min), the reserved connection, and 1,000-row
  `FOR UPDATE SKIP LOCKED` batches, each one transaction that starts with the transaction-scoped
  `pg_try_advisory_xact_lock` (a failed try ends the pass) (≤ 20 per table per pass, 10 s deadline), and minute, 5-minute and
  session pruning.
- **Tests:**
  - every decision-table row and every `202` result;
  - **concurrent session admission** (5 → 4 through two instances);
  - the cap refusing, not evicting;
  - **stale snapshot overwrites** (duplicate, stale, ended, refused and rate-limited reports change nothing in the
    snapshot or freshness);
  - snapshot order across sessions and a simulated database clock step back;
  - **deduplication horizon**:
    - every duplicate or stale delivery within 48 h is a no-op;
    - a lone replayed `seq > 1` report after pruning gives `rebaselined`;
    - a documented-limit test shows that consecutive replays after pruning are counted again;
    - `sent_at` never changes a decision;
  - an initial report beyond `G`;
  - the conservation property (C5);
  - one report through two instances counted once;
  - an ambiguous commit (the #73 commit-proxy pattern);
  - **multi-session buckets** at each resolution (the same minute, 5-minute bucket and hour; different minutes of
    one hour → only the hour; a restart flagged conservatively);
  - gap-spanning reports (counts and `counter_ms` in the receipt bucket only, no rows for missing minutes,
    `gap_reports`);
  - 1 Hz gauges `null` in a short final report;
  - `clock_skew_ms` negative and at its bounds;
  - **overflow boundaries** in every resolution, with the `saturated` counter;
  - the rate limit at both levels;
  - `503 busy` before authentication;
  - **housekeeping isolation** (with the statistics tables locked; with report transactions holding rows; two
    instances never running batches at once; the lock released at `COMMIT`, at `ROLLBACK` and on connection loss;
    backlog; kept tables);
  - **readiness isolation** (telemetry privilege missing or store failing leaves the statistics writer running, and
    the reverse);
  - pending migration disabling both, per #73.

### Step 6: web read model and pages

- `internal/web/admin/stats`:
  - telemetry status inside an up schema;
  - per-group queries;
  - rates over observed intervals;
  - gauge sample counts;
  - suppression of `multi_session` buckets;
  - the notes `spans_gap`, `open`, `multiple_sessions`, `sparse_samples` and `saturated`;
  - freshness with the precedence of spec §8.4, using database time;
  - the cache per `(crawler, group, range, end)`.
- `internal/web/admin`:
  - the routes;
  - the crawler page;
  - the list columns;
  - uPlot charts reusing the Task 09 code.
- Tests:
  - access classes, `400`, `404`;
  - gaps are not zero;
  - suppression and notes;
  - each freshness row;
  - degradation;
  - **privacy scoped to telemetry data**: the telemetry JSON and telemetry sections contain no address, URL or path,
    while the existing registry and activity fields stay visible;
  - the frontend self-test in CI.

### Step 7: documents (spec §13)

- The normative `docs/specs/crawler-telemetry-v1.md`.
- Amendments to `statistics-v1.md`, `crawler-ingest-delivery-v1.md`, `web-v1.md` and `AGENTS.md`.
- `operator-statistics.md`, `crawler.md`, `web-deployment.md` (the grant note), `projects_differences.md` and
  `docs/wip/README.md`.
- The documentation name test.

### Step 8: validation

- Run locally:
  - `go build ./...`;
  - `go vet` (both tag sets);
  - the lint gate (0 issues);
  - the focused tests of each changed package on PostgreSQL 17;
  - the focused PostgreSQL 16 migration validation;
  - `govulncheck` (no new dependency is expected).
- In CI: the full suite, the race suite and the migration end-to-end tests on PostgreSQL 17. They are not duplicated
  locally.

### Step 9: qualification and report

- Measure C1–C8 with the real binaries on synthetic data, into `docs/wip/11-measurements/`.
- Report in `docs/wip/11-crawler-telemetry-report.md`, listing every deviation from the spec as a ruling for the
  owner.

## Risks

| Risk | Mitigation |
|---|---|
| Six tables of about 130 typed columns make long, error-prone DDL | Generated once from one inventory, frozen as literals, and checked against it by a test |
| The store transaction grows complex (admission, decision, snapshot) | Each part is a separate function under one transaction. Every decision-table row and every review case has a named test, and the property test covers combinations |
| The 5-minute table dominates storage | Measured in C6. If it is far off the estimate, the owner decides before the migration is published (published migrations are immutable) |
| The retention scan without a time index is slow | C7, with an index added in the same migration before publication if needed |
| A crash loop exhausts the 64-session cap | Refused sessions are counted and shown, and delivery is unaffected. The cap and the refuse-not-evict choice are R4 in spec §14.2 |
| A missing web grant hides telemetry | Separate status naming the privilege; the documented grant (U6) |
| Mixed versions during upgrade | Spec §11, including #73's whole-schema status for a pending migration |

## Not in this task

- A `/metrics` endpoint.
- Alerting.
- Configuration history.
- Changes to the existing `agg_*` statistics or the existing crawler counters.
- A CLI to delete telemetry.
- Publication of a release or tag.
