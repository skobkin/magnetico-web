# Task 11: crawler telemetry (#72), implementation plan

**Status:** DRAFT revision 1 for owner review, together with the specification
[`11-crawler-telemetry-spec.md`](11-crawler-telemetry-spec.md). Nothing is implemented. The work starts only after
the owner approves the specification, the amendments to the normative documents (spec §13), and the open decisions
U1–U14 (spec §14).

**Prerequisite.** #73 is merged (`master` `63b2585c`): versioned schema migrations, `internal/opstats/migrations`
with the frozen RC2 baseline, and the repocheck migration rules. Telemetry is the first real migration of
`magnetico_stats`.

**Scope rules.**

- One PR, with one commit per step below.
- No unrelated refactoring.
- The delivery protocol, the record format, `magneticod`, `magnetico_ingest`, the existing statistics tables and the
  #70 summary line do not change.
- No production database is used. Tests use disposable PostgreSQL 17 (CI) and 16 (local), as for #73.

## Acceptance criteria (fixed before any measurement)

| # | Criterion | How it is measured |
|---|---|---|
| C1 | Telemetry never changes crawling or delivery | Crawler against a fake ingest whose telemetry endpoint is in each of four modes: OK, `503`, hangs until the timeout, missing (`404`). Throughput of a synthetic DHT feed (results offered → records acknowledged) stays within 5 % of telemetry disabled, over 10 min per mode |
| C2 | Telemetry never changes ingestion | The Task 09A sabotage with the telemetry tables locked for 5 min while 200 records/s are admitted and 4 crawlers report every 15 s. Admission latency and throughput do not differ from the run without telemetry beyond noise. Submit and exists never return `503` because of telemetry |
| C3 | Bounded crawler cost | Crawler RSS and goroutine count with telemetry on and off differ by a constant, independent of traffic (two traffic levels). CPU per report ≤ 1 ms median on the development machine |
| C4 | Bounded ingest cost | 50 simulated crawlers at a 15 s interval: telemetry transaction p99 ≤ 50 ms; no submit or exists slot or connection used |
| C5 | No double count, no fabrication | Property test (spec §12) over ≥ 10,000 random loss, duplication and reordering sequences, plus a concurrent two-instance test: exact conservation |
| C6 | Storage matches the estimate | Measured row width and table sizes after inserting 30 days of minute rows, 365 days of 5-minute rows and 1 year of hourly rows for 1 crawler, against spec §6.6 (±30 %) |
| C7 | Retention is bounded | Pruning a 1-day backlog for 10 crawlers finishes in passes under the 10 s deadline. `EXPLAIN` of the prune is recorded, and an index is added if a pass misses its deadline |
| C8 | UI | Every chart renders in headless Chrome with gaps, notes, stale data and degraded states (Task 09B method). No secret, address or path appears in any response |

## Steps

### Step 1: wire types and validation (`internal/telemetry`)

- A new package shared by crawler and ingest: the report structs (spec §3.1), the **metric inventory table** (one Go
  slice: key, kind, group, unit, source note), the strict decoder (`DisallowUnknownFields`, duplicate-key detection,
  trailing data), `Validate` with the bounds and grammars of §3.1 and §4.9, and the `build` grammar shared with the
  SQL `CHECK`s.
- Tests:
  - decoding and validation tables;
  - every inventory key present in the struct and vice versa;
  - the struct has no string fields except `build`, and no maps or slices.

### Step 2: crawler instrumentation (new sources, spec §4 "new")

- `dht/mainline`:
  - atomic counters for messages received and sent, UDP read and write errors, bootstraps and routing-table
    clearings, incremented at the existing `stats.Inc…` call sites;
  - a locked accessor for the routing-table node count;
  - `dht.Manager` exposes a snapshot.
- `internal/crawler`:
  - `dht_results` in `Pipeline.Offer`;
  - `precheck_hashes` and `precheck_missing`;
  - a precheck buffer length accessor;
  - the sender remembers the head `EnqueuedAt` of its last `Peek`;
  - a delivery-health flag accessor.
- The upstream Prometheus counters and the summary line stay unchanged. The summary does not grow (#70 is separate).
- Tests:
  - counters move on the existing DHT and pipeline test rigs;
  - the existing `-race` overflow tests stay green.

### Step 3: crawler collector and reporter (`internal/crawler/telemetry`)

- The collector builds a report from the pipeline, the sink, the queue, the egress policy, the DHT snapshot and a
  runtime reader (`runtime/metrics`, `getrusage`, Linux `/proc` with `null` fallback).
- A 1 Hz sampler with fixed accumulators.
- The reporter: one goroutine, monotonic ticker, one request in flight, skip counting, no retry, pauses per status
  (spec §7.3), and a final report with a 2 s deadline after `Pipeline.Stop`.
- `opflags`: `telemetryInterval` (15 s–15 m, default 60 s) and `telemetryDisabled`, through env, YAML and flag.
  Unknown keys stay rejected.
- `internal/app/crawl.go` wiring. The startup line mentions the interval or "telemetry disabled".
- Tests:
  - fake ingest for every status, `Retry-After` bounds, in-flight skip and the final report;
  - disabled sends nothing;
  - a blocked endpoint does not delay `Pipeline.Stop` beyond its bound plus 2 s;
  - log lines carry no token or body.

### Step 4: the migration and the opstats model

- `internal/opstats/migrations/<ts>__add_crawler_telemetry.go`: literal DDL of spec §6.2 for five tables, generated
  once from the inventory by a test helper and then **frozen as literals** (the file may not refer to the inventory,
  per the repocheck rule). Reversible `Down` with a `DataLoss` text. The `checksums.txt` entry.
- `internal/opstats`: telemetry table descriptors next to `tables`, with telemetry and ingest statistics as two
  groups. `MissingPrivileges(…, group)` checks each group separately (spec §8.5, U6), and existing callers keep
  checking the ingest group only.
- Tests:
  - up, down and up again on PG17 (CI) and PG16 (local);
  - the DDL equals the inventory (the names, types and `CHECK`s that the oracle derives from the inventory);
  - the privacy column-type pin (spec §6.4);
  - the repocheck rules;
  - adoption of an RC2 schema followed by this migration;
  - web sees `pending` → `up` without a restart (the #73 test pattern).

### Step 5: ingest endpoint and telemetry store

- `internal/ingest/telemetry` (store) holds the session-row lock, the decision table of spec §5.2, the delta
  computation, saturating upserts of minute, 5-minute and hourly rows, the latest-row upsert and the receipt
  counters, all in one transaction with a 5 s deadline.
- A dedicated pool of 2 connections, opened only when statistics are enabled. Readiness follows the statistics
  writer's `prepare` state (schema up to date, privileges): while not ready, the endpoint answers
  `503 telemetry_unavailable`.
- `internal/ingest/server`:
  - the route `POST /api/ingest/v1/telemetry`;
  - method → auth → content type, with a 16 KiB `MaxBytesReader` and 4 slots;
  - the error codes of spec §3.2;
  - no change to the submit or exists handlers.
- Recorder attribution (U12): the shared authenticator counters include telemetry; the endpoint-specific counters do
  not. A test pins that a telemetry request changes no `submit_*`, `exists_*`, `records_*` or `rejected_*` counter
  except the authentication classes.
- Housekeeping: prune minute (30 d), 5-minute (365 d) and session (48 h) rows in bounded batches, inside the existing
  housekeeping slot after a successful flush.
- The shutdown budget is unchanged. A telemetry handler is an HTTP handler and drains within `HTTPGrace`.
- Tests:
  - every row of the decision table;
  - the aggregation oracle;
  - the conservation property test (C5);
  - two instances and one session concurrently;
  - an ambiguous commit (the commit-proxy pattern from #73);
  - saturation;
  - retention, including session prune followed by `rebaselined`;
  - every `telemetry_unavailable` cause;
  - delivery unaffected while the telemetry tables are locked.

### Step 6: web read model and pages

- `internal/web/admin/stats`:
  - telemetry status (separate from the ingest statistics status);
  - queries per group and range that select only the needed columns;
  - rate, coverage and mean computation (spec §6.3) and notes (`spans_gap`, `partial`, `concurrent_sessions`);
  - a cache entry per `(crawler, group, range, end)` under the existing immutable-cache rules.
- `internal/web/admin`:
  - `GET /admin/crawlers/{id}` and `GET /admin/api/crawlers/{id}/series`, both `Admin` / `AdminJSON` and `GET` only,
    with strict parsing;
  - Telemetry and Version columns in the crawler list;
  - templates and uPlot charts reusing the Task 09 chart code (no new frontend dependency).
- Tests:
  - access classes (anonymous, non-admin, demoted);
  - `400` and `404`;
  - gaps are not zero;
  - degradation with a missing grant or a pending migration;
  - a cached or stale label;
  - real responses contain no address, URL or path;
  - the frontend self-test of the chart code in CI (the existing Node step).

### Step 7: documents (spec §13)

This step makes the spec normative (`docs/specs/crawler-telemetry-v1.md`) and applies the amendments to:

- `statistics-v1.md`;
- `crawler-ingest-delivery-v1.md`;
- `web-v1.md`;
- `AGENTS.md`;
- `operator-statistics.md`;
- `crawler.md`;
- `web-deployment.md` (the grant note);
- `projects_differences.md` (the table, rationale, diagram and date);
- `docs/wip/README.md`.

The documentation test compares the metric names in the spec with the inventory and the DDL.

### Step 8: full validation

- `go build ./...`, `go vet` (both tag sets), the lint gate (0 issues), and the full suite with
  `MAGNETICO_TEST_REQUIRE_POSTGRES=1` on PG17.
- The #73 migration end-to-end tests including the new migration, on PG17 and PG16.
- The race suite.
- `govulncheck` (no new dependency is expected).

### Step 9: qualification and report

- Measure C1–C8 with the real binaries on synthetic data. Measurements go under `docs/wip/11-measurements/`.
- Report: `docs/wip/11-crawler-telemetry-report.md`, listing every deviation from the spec as a ruling for the owner.

## Risks

| Risk | Mitigation |
|---|---|
| Five tables of about 122 typed columns make long, error-prone DDL | DDL is generated from one inventory, frozen as literals, and checked against the inventory by a test |
| The 5-minute table dominates storage (U13) | Measured in C6. If it is far above the estimate, the owner decides on U13 before the migration is published (a published migration is immutable) |
| An unnoticed missing grant hides telemetry | Separate status naming the privilege; documented grant step (U6) |
| Crawler shutdown grows by 2 s | Documented in crawler-ingest-delivery-v1 §8; the final report is skipped when telemetry is disabled or paused |
| Mixed versions during upgrade | Spec §11 matrix; documented order ingest first; the crawler pauses on `404` or `unsupported_version` instead of retrying every minute |
| The retention scan without a time index becomes slow | C7 measures it; a `bucket_start` index is added in the same migration before publication if needed |

## Not in this task

- A `/metrics` endpoint.
- Alerting.
- Configuration history.
- Any change to the existing `agg_*` statistics.
- A CLI to delete telemetry.
- Publication of a release or tag.
