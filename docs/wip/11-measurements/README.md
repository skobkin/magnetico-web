# Task 11 measurements (crawler telemetry, #72)

Raw results of the qualification in [`../11-crawler-telemetry-report.md`](../11-crawler-telemetry-report.md) §3.
All runs used synthetic data on one host (Linux amd64, 8 CPUs) with a disposable PostgreSQL 17.12 container
(`postgres:17-alpine`, trust authentication) and, for the migration validation, PostgreSQL 16.16
(`postgres:16-alpine`) as well as 17.12. No production database, no live DHT and no external network were used.

| File | Criterion | Produced by |
|---|---|---|
| `c1.jsonl` | C1: delivery throughput with the reporter in four endpoint modes against disabled (3 rounds × 200,000 records) | `MAGNETICO_TELEMETRY_C1_RECORDS=200000 go test -tags loadtest -run TestQualifyC1 ./internal/crawler/telemetry/` |
| `c2.jsonl` | C2: admission at 200 records/s with 4 reporting crawlers, the telemetry tables unlocked and locked, against controls (2 min each) | `go test -tags loadtest -run TestTelemetryQualifyC2 ./internal/e2e/cli/` |
| `c3.txt`, `c3-run.sh`, `c3-fake-ingest.py` | C3: CPU per report (benchmark) and the idle crawl binary's RSS with telemetry on and off | `go test -bench BuildReport ./internal/crawler/telemetry/`; `c3-run.sh <binary> <true\|false> 60` |
| `c4.jsonl` | C4: 50 crawlers at 15 s through 2 ingest instances (3 min), connections by application, a 40-request burst | `go test -tags loadtest -run TestTelemetryQualifyC4 ./internal/e2e/cli/` |
| `c6.jsonl` | C6: table sizes after 30 days of minute rows, 365 days of 5-minute rows and 1 year of hourly rows for one crawler | `go test -tags loadtest -run TestQualifyC6 ./internal/ingest/telemetry/` |
| `c7.jsonl` | C7: pruning a one-day backlog of 10 crawlers over 30 days of live rows, with the statistics tables locked and report transactions holding rows; the `EXPLAIN` of the prune | `go test -tags loadtest -run TestQualifyC7 ./internal/ingest/telemetry/` |
| `c8.jsonl`, `c8-browser.js`, `c8-crawler-page.png` | C8: the crawler list and pages in headless Chrome 159 (DevTools protocol), every freshness state, the charts, notes, range and navigation, privacy, console errors; then a pending migration | `TestTelemetryQualifyC8Browser` (`MAGNETICO_TELEMETRY_C8_HANDOFF=<dir>/handoff.json`) with `c8-browser.js` in `node:22-alpine` against `chromedp/headless-shell` (commands in the script header) |
| `pg16-migration-validation.txt`, `pg17-migration-validation.txt` | the focused PostgreSQL 16 and 17 validation of the regenerated telemetry migration (up, down, up; the CHECKs; RC2 adoption followed by it; the end-to-end upgrade and rollback; the restricted roles; the round-2 store tests) | see the file headers |

Every harness writes JSON lines to `MAGNETICO_TELEMETRY_OUT` when it is set; the database DSN is the usual
`MAGNETICO_TEST_POSTGRES_DSN` with `MAGNETICO_TEST_REQUIRE_POSTGRES=1`.
