# Task 11: crawler telemetry (#72), implementation report

**Status:** implemented on the branch `docs/crawler-telemetry-plan` (PR #77), as the owner asked: the approved
specification and plan revision 3 ([spec](11-crawler-telemetry-spec.md), [plan](11-crawler-telemetry-plan.md)).
The normative contract is [`docs/specs/crawler-telemetry-v1.md`](../specs/crawler-telemetry-v1.md). The owner's
first implementation review accepted rulings R-1 to R-7 and deviations D2 and D4–D7, accepted D1 and D3 as
**partial qualification only** (active-crawler throughput and resource use are deferred to the RC3 production soak),
and required four corrections; they are applied (§7). The second review accepted the independent code-review fixes
of `d2c92ca9` and required five more corrections; they are applied (§8). No tag, no image, no publication; no
production database was used.

## 1. What was built, step by step

| Step | Commit | Content |
|---|---|---|
| 1 | `ce5fbb42` | `internal/telemetry`: the inventory (59 counters, 15 gauges, 16 configuration values), the report struct, a strict decoder (unknown and duplicate keys, trailing data, non-integers, missing keys, wrong types) and encoder, `Validate` with every bound of spec §3.1 (the gauge `sum` check in 128-bit arithmetic), the build grammars shared with the SQL `CHECK`s, the saturating SQL addition |
| 2 | `17778103` | Crawler instrumentation: DHT atomics next to the upstream `stats` calls and a locked routing-table size; `dht_results`; the disjoint precheck counters, each requested hash classified once; the precheck buffer length; the sender's remembered queue head, cleared when `Ack` or `Quarantine` removes it; the delivery-outage flag. The #70 summary line is unchanged (pinned byte for byte) |
| 3 | `651c8e68` | `internal/crawler/telemetry`: exactly two goroutines (1 Hz sampler, reporter), synchronous sends with a 10 s timeout, the pause rules of §3.2, `seq` per transmitted report, `Shutdown(final)` with a 2 s final report; `--telemetry-interval` (15 s–15 min, default 60 s) and `--telemetry-disabled`; `Client.SendTelemetry` |
| 4 | `404dfa43` | The first real migration of `magnetico_stats`, `2026_11_29_043454__add_crawler_telemetry`: six tables rendered once from the inventory by a generator and frozen as literals, checksum pinned; the living definitions generate the same catalog (drift test); the statistics and telemetry **privilege groups**; `advisory.TelemetryHousekeeping` |
| 5 | `d8f567db` | `POST /api/ingest/v1/telemetry` (slot before authentication, in-process rate limit, strict body) and `internal/ingest/telemetry`: one transaction per report on its own 2 + 1 connection pools (crawler lock row, database receipt clock, database rate window, session admission, decision table, saturating upserts of three resolutions with `session_id`/`multi_session`, snapshot from advancing reports only, receipt diagnostics), separate telemetry readiness, housekeeping in `SKIP LOCKED` batches each taking the transaction-scoped try-lock |
| 6 | `8e15de9c` | Web: `/admin/crawlers/{id}`, `/admin/api/crawlers/{id}/series`, the list's Telemetry and Version columns, freshness by the precedence of §8.4 on the database clock, rates over observed intervals, suppression of multi-session buckets, the five notes; `admin.js` draws both series shapes |
| 7 | `b11bc673` | The normative contract, the amendments of spec §13 and a documentation test (contract names = inventory) |
| 8 | `1f23c2d4` | Local validation per the owner's policy (§4); one test scope fix found by it |
| 9 | `05f0ecc2` | Qualification C1–C8 (§3), measurement harnesses (build tag `loadtest`), this report |
| 10 | `de374b26` | The four review corrections of round 1 (§7) |
| 11 | `d2c92ca9` | The independent code-review fixes (accepted in round 2) |
| 12 | `385e2886` | The five review corrections of round 2 (§8), including the regenerated telemetry migration |
| 13 | this commit | The PostgreSQL 16 and 17 migration validation records of the regenerated migration; this report |

## 2. Rulings for the owner

The approved text left these points open or the implementation had to settle them. They are recorded in the
contract's §15 (I1–I14); the ones that change something already approved, or touch #73 code, are listed here.

| # | Ruling | Why |
|---|---|---|
| R-1 (I1) | `log_level` travels as an integer code 0–3, not as the string enum | The spec also says the report has **no string field outside `build`**; the two statements could not both hold. The page shows the name |
| R-2 (I5) | `PrecheckExisting` now counts the **requested** hashes classified as existing, each once (before: `len(response.Exists)`) | Exact conservation of §4.2 even for a response that repeats a hash or names one that was not requested. Identical for a conforming server; the summary line's format is unchanged. The plan said the existing counters stay unchanged: this is the one exception, and it only removes an over-count |
| R-3 (I4) | The telemetry privilege group includes `SELECT` on `schema_migrations` and `stats_version` | Every status check reads them; without it a telemetry-only role could not evaluate whether the schema is up |
| R-4 (I14) | `schemamig`'s **test** catalog joins tables wider than 99 columns in nested `concat_ws` groups | A PostgreSQL function takes at most 100 arguments, and the telemetry rows have 128 columns. Tables of up to 99 columns keep the previous expression, so every pinned RC2 digest is unchanged. It is used by the catalog tests only |
| R-5 | Tests and helpers that simulated an RC2 schema by dropping only `schema_migrations` now also drop the telemetry tables; the end-to-end histories expect this release's migrations between the baseline and the synthetic one | The RC2 structure has no telemetry tables; the expectations follow the code instead of hard-coding the migration id |
| R-6 (I6, I7) | `Retry-After` values and the store's failure backoff (5 s doubling to 60 s) | Not fixed by the spec; the crawler bounds every pause to [interval, 15 min] anyway |
| R-7 (I9) | Month and year are rolling 30 and 365 days; `end` is an RFC 3339 time aligned to the resolution | "1 month" is not a fixed number of hourly points |

## 3. Qualification (criteria fixed before measuring)

| # | Criterion | Method actually used | Result | Verdict |
|---|---|---|---|---|
| C1 | Telemetry never changes crawling or delivery; shutdown within the bound + 2.5 s with a hanging endpoint | **Deviation D1.** In process: the real sender, SQLite queue, HTTP client and ingest handler draining 200,000 records, with the reporter on the same client every **50 ms** (300 × the legitimate maximum) and its endpoint OK, `503`, hanging or `404`, against telemetry disabled; 3 rounds | Mean records/s: disabled 46,969; OK +0.7 %, `503` +4.3 %, hang −0.1 %, `404` +3.0 % (run-to-run spread ±5 %). Reporter shutdown with a hanging endpoint 2.00 s; unit test pins ≤ 2.5 s | **Partially verified** (D1 accepted as partial): the in-process delivery path is met within 5 %; active-crawler throughput is deferred to the RC3 production soak |
| C2 | Telemetry never changes ingestion or the ingest statistics | **Deviation D2.** Real `ingest` binary, 200 records/s admitted, 4 crawlers reporting every 15 s; conditions control / telemetry on / telemetry tables locked ACCESS EXCLUSIVE / control, **2 min each** | Admission 200 records/s in every condition; p50/p95/p99 ms: control 2.64/3.15/4.94, on 2.66/3.16/3.56, **locked 2.95/3.56/3.85**, control 2.59/3.02/3.44. Submit never answered `503`; telemetry answered `503` to all 33 reports while locked; the statistics flush committed in every condition | **Met**; the locked condition's median is 0.3 ms higher while its p99 is below the first control's, which I read as noise; stated, not hidden |
| C3 | Bounded crawler cost: RSS and goroutines differ by a constant; CPU per report ≤ 1 ms median | Benchmark of one report (swap, all reads including `runtime/metrics`, `getrusage`, `/proc`, JSON encoding); the real crawl binary idle for 60 s with telemetry on and off, twice. **Deviation D3:** one traffic level only | CPU **33 µs** median per report (8.9 KiB, 62 allocations; the HTTP send excluded). RSS on 30.7/31.1 MiB, off 31.0/30.7 MiB: no measurable difference. Goroutines: exactly 2 by construction (tests), not measured on the binary | **Partially verified** (D3 accepted as partial): CPU per report and idle RSS are met; resource use of an active crawler is deferred to the RC3 production soak |
| C4 | Bounded ingest cost: 50 crawlers at 15 s through 2 instances; transaction p99 ≤ 50 ms; no submit or exists slot or connection; ≤ 2 telemetry requests inside the authenticator | Real binaries, 50 registered crawlers, **3 min** (D4); latency is the HTTP round trip (an upper bound of the transaction); connections sampled by application name every second; a 40-request burst | Report latency p50 5.5 ms, p95 7.8 ms, **p99 12.2 ms**, max 37 ms; 601 of 601 stored. At most 2 `magnetico-telemetry` connections observed. Burst: **2 accepted, 38 `503 busy`** (the slot before authentication) | **Met** |
| C5 | Deduplication within 48 h and no fabrication | Property test: **10,000** random sequences (loss, duplication, reordering, restarts, pauses beyond G, final reports) on the decision logic; **150** of them through the database, which must give the model's result for every delivery, its totals and a minute row exactly for the minutes with a stored report (**deviation D5**); the documented-limit test; concurrent tests | All exact: Σ stored ≤ truth, equal when nothing was rebaselined; no row without a stored report; 5 sessions through 2 instances → 4 stored, 1 refused; one report through 2 instances → counted once; replay after pruning counted again as stated | **Met** |
| C6 | Storage within ±30 % of the estimate | Realistic rows (every counter non-zero, every gauge measured), `VACUUM ANALYZE`, `pg_total_relation_size` | Row 1,064 B (estimate ≈ 1.1 KiB). Minute 30 d **51.3 MiB** (46, +11 %), 5 min 365 d **124.7 MiB** (110, +13 %), hourly 1 y **10.4 MiB** (9, +16 %); ≈ 176 MiB per crawler steady state + 10 MiB a year | **Met** |
| C7 | Housekeeping bounded and isolated; `EXPLAIN` recorded; an index added if a pass misses its deadline | 10 crawlers × 31 days of minute rows (431,790 live, 14,660 expired), the statistics tables locked and a report transaction holding 50 expired rows; `Store.Prune` (the code the 10-minute timer runs, **deviation D6**) | Pass 1: **14,610 rows in 0.15 s** (17 batches); pass 2: nothing left but the 50 held rows. The prune uses the primary-key index (`Index Scan … Index Cond: bucket_start < now() − 30 days`), so **no extra index is needed** | **Met** |
| C8 | Every chart renders with gaps, notes, suppressed buckets, stale data and each freshness state; no address, URL or path in telemetry data | Real `web` binary, headless Chrome 159 over the DevTools protocol (D7: data inserted by SQL), signed in as an administrator; 25 checks, then a pending migration (4 checks) | **All 29 checks pass**: the five freshness states on the list and the pages, eight cards with plots, the four notes, gaps as "–", suppressed rates keeping counts, the hour range and earlier/later navigation, no address/URL/path in the telemetry sections, version, configuration and clock skew shown, no console error or CSP violation; *unavailable* with the reason and no charts while the migration is pending | **Met** |

**Summary.** Fully verified, by the methods accepted in review: C2, C4, C5, C6, C7, C8. Partially verified: C1
and C3, whose remaining parts (an active crawler's throughput and resource use) belong to the RC3 production soak.
No synthetic DHT harness is built for this PR (owner's decision).

### Deviations from the plan's measurement method (owner's ruling: D2, D4–D7 accepted; D1, D3 accepted as partial)

- **D1 (C1).** The plan asked for the crawl binary fed by a synthetic DHT over 10 minutes per mode. The
  repository has no synthetic DHT feed for the crawler process, and the live DHT is out of scope. I measured the
  only resource telemetry shares with delivery, the HTTP client and its transport, with the real delivery code, at
  300 times the legitimate report rate. Each run was about 4 s long, in 3 rounds. The DHT event loop itself is
  untouched by telemetry, apart from one atomic add in `Offer`.
- **D2 (C2).** I ran 2 minutes per condition instead of 5, in one round.
- **D3 (C3).** Only the idle level was measured. A second traffic level needs the synthetic DHT feed of D1.
- **D4 (C4).** I ran 3 minutes, and the latency is the HTTP round trip rather than the transaction alone. That
  makes it a stricter figure.
- **D5 (C5).** 10,000 sequences ran on the pure decision logic, and 150 ran through the database, checked against
  it report by report. 10,000 sequences through PostgreSQL would take about 4 minutes per run, which is too slow
  for the ordinary suite.
- **D6 (C7).** I called `Store.Prune` directly, which is the code the binary's timer runs, instead of waiting for a
  10-minute timer. `TestTelemetryHousekeepingRunsInTheService` shows the timer pruning in the real service.
- **D7 (C8).** The telemetry rows were inserted by SQL rather than sent by crawlers. The ingest path is covered by
  C4 and the store tests.

## 4. Validation (owner policy: PostgreSQL 17 in CI, focused PostgreSQL 16 locally, full and race suites in CI)

Run locally before the review corrections of §7, every one green (§7 and §8 list what was run again after them; the
PostgreSQL 16 and 17 migration records now name head `385e2886`, after the migration was regenerated):

- `go build ./...`, `go vet ./...`, `go vet -tags loadtest,diag ./...`, `go vet -tags telemetrygen ./internal/opstats/`;
- `golangci-lint fmt --diff ./...` and `golangci-lint run ./...` (0 issues);
- the focused packages of every step on PostgreSQL 17.12: `internal/telemetry`, `internal/crawler/...`, `dht/...`,
  `opflags`, `internal/app`, `internal/opstats/...`, `internal/schemamig/...`, `internal/advisory`,
  `internal/ingest/telemetry`, `internal/ingest/server`, `internal/ingest/stats`, `internal/web/admin/...`,
  `internal/web/ui`, `internal/repocheck`, and the affected end-to-end migration tests (`TestRC2DatabaseUpgradesWithEveryRowKept`,
  `TestContainerUpgradeOrdersConverge`, `TestSchemaMigrationCLI`, `TestRollbackLetsThePreviousVersionStart`,
  `TestVerifyOnlyAndRestrictedRoles`, `TestSchemaUpDiagnostics`, `TestMigrateStatsSchemaInitBinary`);
- the front-end self-tests (`node:22-alpine`, 32 tests, 4 of them new);
- the focused PostgreSQL 16.16 validation: up, down, up; RC2 adoption followed by the telemetry migration; the
  end-to-end upgrade and rollback ([`11-measurements/pg16-migration-validation.txt`](11-measurements/pg16-migration-validation.txt)),
  repeated on 16.16 and 17.12 for the regenerated migration in round 2 (§8);
- `govulncheck ./...` with Go 1.27.4: no vulnerabilities; `go.mod` and `go.sum` are unchanged.

Not run locally, by the policy: the full suite, the race suite and the whole migration end-to-end group. CI runs
them on PostgreSQL 17.

## 5. What is not verified

- Telemetry against the live DHT, or from a crawler on another host behind a real proxy.
- An active crawler's delivery throughput with telemetry on (C1) and its resource use (C3): deferred to the RC3
  production soak.
- C2 at the full 5 minutes per condition (D2, accepted).
- The full and race suites and any CI run of this branch at the time of writing (CI runs them).

## 6. Owner decisions

1. Rulings R-1 to R-7: accepted in review.
2. Deviations: D2 and D4–D7 accepted; D1 and D3 accepted as partial qualification only.
3. Round 2: the code-review fixes of `d2c92ca9` accepted; five corrections required and applied (§8).
4. Remaining: review of the corrections in §8, then the merge of PR #77. There is still no RC3 tag.

## 7. Review corrections (round 1)

| # | Required | Change | Tests |
|---|---|---|---|
| 1 | Enforce the live-session cap when an inactive session becomes active again; keep its deduplication state when refused | `Store.submit` admits a known, not ended session that is not live (`last_received_at < received_at − G`) only if an advancing report (`stored` or `rebaselined`) finds fewer than 4 live sessions; it needs no retained slot. A refused reactivation writes nothing but `reports_refused_sessions`. The decision model of the property test applies the same rule. Spec §5.3: a decision-table row and an admission bullet | `TestReactivationRespectsTheLiveCap` (fails without the fix): refused at the cap with the session row byte-identical, a duplicate still a duplicate, then stored against the preserved state (delta 4) once a slot frees; a live session at the cap is never refused |
| 2 | Web degradation isolation, both directions; telemetry readable without grants on the statistics tables; #73 whole-schema validation kept | The telemetry status is the #73 whole-schema status plus `SELECT` on the telemetry group only (`Reader.groupState`); the statistics status keeps its own group. On the crawler list and page the telemetry reads run on their own 1 s bound (`TelemetryReadTimeout`) inside the 3 s cached load; a failure or timeout shows telemetry as *unavailable* with a reason and keeps the registry and activity. In the other direction the activity join runs on its own 1 s bound (`ActivityReadTimeout`) and, if it fails, the registry is read again without activity. Spec §6.8, §8.4 row 1, §8.5 | `TestTelemetryDegradationIsolation`: telemetry tables locked (page and list keep registry and activity, telemetry unavailable, within the bounds); `crawler_activity` locked (registry without activity, telemetry *reporting*); a role without grants on the statistics tables (telemetry readable, the dashboard's statistics unavailable, a pending migration still makes telemetry unavailable) |
| 3 | Bound readiness checks and transaction cleanup; no `context.WithoutCancel` rollback without a fresh deadline; stop housekeeping concurrently with the ingest shutdown | A readiness evaluation is bounded at 2 s (`ReadinessTimeout`); a timeout is transient (`telemetry_unavailable`, 60 s) and enters the failure backoff instead of being cached. Every telemetry rollback (report transaction, prune batch) runs on a fresh 2 s deadline (`rollback`, `CleanupTimeout`). Housekeeping is cancelled together with the consumer and the HTTP server and must return by the end of the handlers' grace, so it adds nothing to the worst-case shutdown; otherwise it is abandoned (`ErrShutdownIncomplete`). Spec §6.8 | `TestReadinessCheckIsBounded` (`schema_migrations` locked: refused in ≈ 2 s, the next report refused at once during the backoff, recovery); `TestCancelledReportLeavesNoTransaction`; `TestShutdownStopsHousekeepingConcurrently` (housekeeping cancelled before the consumer grace ends); `TestShutdownAbandonsStuckHousekeeping` (≈ the handlers' grace, not twice) |
| 4 | Safe numeric conversions in the presentation layer | Durations shown from gauges in seconds (up to 2^44, beyond a `time.Duration`), uptime and clock skew are formatted in integer seconds (`fmtSeconds`). Database ages saturate (`ageSeconds`, `addAge`), and the freshness threshold clamps the stored interval to its accepted 15–900 s first | `TestCrawlerPageNumericBoundaries` (every gauge at 2^44, every configuration value at its maximum, the largest uptime and both skews; no negative number rendered); `TestTelemetryNumericBoundaries` (ages at ±∞, NaN and the saturation edge; intervals at the int64 extremes) |

The bounds (2 s readiness and cleanup, 1 s for each web read) are chosen to fit inside the existing budgets: the 5 s
report deadline and the 3 s web cache load. The other numeric conversions of the presentation layer were reviewed
and need no change: rates and means are `float64` divisions guarded by a positive denominator, gauge sums are
`bigint` columns capped at 2^62, and the clock skew is clamped to ±2.6·10^12 ms at ingest.

Validation of the corrections, by the owner's policy: `go build ./...`, both `go vet` tag sets, the lint gate
(0 issues) and the affected packages on PostgreSQL 17.12 (`internal/ingest/...`, `internal/web/...`,
`internal/opstats/...`, `internal/telemetry/...`, `internal/crawler/...`). The full and race suites are left to CI.

## 8. Review corrections (round 2)

| # | Required | Change | Tests |
|---|---|---|---|
| 1 | Decouple the database rate window from the clamped receipt time; reset it on a backward clock step; keep the in-process limiter; amend I8 | The report transaction reads the receipt time `GREATEST(clock, last_received_at + 1 µs)` and the database clock itself in one statement (`selectStateSQL`). The receipt time still orders the snapshot and keys the buckets; the rate window keys on the minute of the database clock, and any other minute than the window's, an earlier one after a backward step included, starts a new window. `Retry-After` counts to the end of the database-clock minute. The in-process token bucket is unchanged. Spec §3.3, §5.1, the DDL comment, I6 and I8 | `TestRateWindowAfterAClockStepBack` (fails on the previous code): 16 reports, a one-hour step back, 16 more accepted with receipt times still strictly increasing in the old minute, the 17th limited with `Retry-After` by the database clock, the clock forward again opens another window; `TestDatabaseRateWindow` unchanged. A test-only clock parameter (`$2`, `NULL` in production) lets the tests move the database clock with the receipt time |
| 2 | Gauge CHECKs: when n > 0, min and max explicitly non-NULL; regenerate the unpublished migration and its checksum; keep every published migration; repeat the PostgreSQL 16 and 17 validation | The living definition adds `<g>_min IS NOT NULL AND <g>_max IS NOT NULL` to the `n ≥ 1` branch of every gauge CHECK of the three series tables. `2026_11_29_043454__add_crawler_telemetry` was regenerated with the `telemetrygen` generator under the same id and its line in `checksums.txt` updated; the RC2 baseline and its checksum are unchanged (diff verified). Spec §6 DDL and I3 | `TestTelemetryChecksRefuseOutOfRangeRows`: NULL min, NULL max, both NULL with sum 30 and with sum 0, against `n = 0` with both NULL still accepted. Focused validation on PostgreSQL 16.16 and 17.12, 24 tests each, all green ([pg16](11-measurements/pg16-migration-validation.txt), [pg17](11-measurements/pg17-migration-validation.txt)): up, down, up; the CHECKs; RC2 adoption followed by the migration; the frozen baseline; the end-to-end upgrade, rollback, schema CLI and restricted roles; the round-2 store tests |
| 3 | Report-time gauges: n = 1 and min = max = last = sum; amend the specification and validation tests | `Report.Validate` requires all four equalities for a report-time gauge; the crawler already sends one sample that way. Spec §3.1 (the `sum` row), §4 and I16 | `TestBounds`: `n = 0`, `min < last`, `max > last`, `sum < last` refused; a measured 0 accepted; the earlier cases kept |
| 4 | Distinguish unavailable telemetry from empty series: 503 with controlled Problem JSON, last-known-good kept and labelled, an empty 200 only for a successful read; test the API and the front end; leave the statistics series route unchanged | The series load fails with `*TelemetryUnavailableError` (a fixed detail for a read failure or timeout, another for a schema not up or missing telemetry grants) instead of building an empty series. The cache then serves the query's last-known-good series with `freshness.stale = true` and its `fetched_at`, or the handler answers `503` (`temporarily-unavailable`, "Crawler telemetry unavailable", `Retry-After: 30`, no driver text). `admin.js` shows "The crawler telemetry cannot be read just now." for a 503 on a telemetry chart; statistics charts keep their message. `/admin/api/series` is untouched. Spec §8.1, I17; web-v1 §6.1 | `TestTelemetrySeriesRouteDistinguishesUnavailableFromEmpty` (HTTP, database-backed: empty 200 with null values and fresh; grants revoked: the cached query 200 stale, an uncached query 503 with the Problem and no internals; the statistics route still 200); `TestTelemetrySeriesUnavailableIsNotEmpty` (tables locked: stale last-known-good, then the read-failure error; a role without telemetry grants: the not-readable error); front-end `telemetryUnavailableIsAnErrorNotNoData`, `telemetryEmptySeriesIsNoDataNotAnError`, `telemetryStaleSeriesIsDrawnAndLabelled` |
| 5 | Live-session admission with mixed reporting intervals: each session's liveness by its own last accepted interval; keep the per-report gap semantics | The session row stores `last_interval_s` (the `telemetry_interval_s` of its last advancing report, CHECK 15–900; part of the regenerated migration). The live count computes each row's `G_s = max(5 × last_interval_s, 15 min)` in SQL, and the reactivation check uses the session's own `G_s`; the decision table still uses the incoming report's `G` for `covered > G` and the initial `uptime_ms ≤ G`. Spec §5.3, the DDL, I15 | `TestLivenessUsesEachSessionsOwnInterval` (three of its cases fail on the previous code): long-interval sessions stay live for a short-interval newcomer (refused, then admitted past their own G); short-interval sessions past their G do not block a long-interval newcomer; reactivation judged by the session's own interval (refused, `last_interval_s` unchanged); the interval recorded by advancing reports only; a report's own G still decides its gap. The property model and its random sequences now give each process one of 15, 60, 300 or 900 s |

The qualification figures of §3 are unaffected: C6 and C7 measure the series tables, whose columns did not change
(only their CHECKs), and the session table gains one `bigint` per row (at most 64 rows per crawler).

Validation of the round-2 corrections, by the owner's policy: `go build ./...`, `go vet` with the default,
`loadtest,diag` and `telemetrygen` tags, the lint gate (0 issues), the affected packages on PostgreSQL 17.12
(`internal/web/...`, `internal/ingest/...`, `internal/opstats/...`, `internal/telemetry/...`, `internal/crawler/...`,
`internal/app/...`, `internal/repocheck/...`, `internal/schemamig/...`), the telemetry, migration and schema tests of
`internal/e2e/cli`, the front-end self-tests, and the focused PostgreSQL 16 and 17 migration validation above. The
full and race suites are left to CI.
