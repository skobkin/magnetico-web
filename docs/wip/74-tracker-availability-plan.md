# Task 74: tracker availability check (#74), implementation plan

**Status:** revision 1, **approved by the owner** (2026-11-30), and implemented; the report, with the deviations, is [`74-tracker-availability-report.md`](74-tracker-availability-report.md).

**Branch:** `feat/74-tracker-availability` from `origin/master` `9fd78700`.

## Context

Issue #74 asks for a way to find dead trackers so the owner can prune the list. Today `magnetico web tracker list` prints `position  id  url`, and web-v1 §8.3.4 already says some seed hosts are "probably defunct (this is **not verified**)". The issue's preferred form is a regular check, about once a day, whose result appears on the read-only admin trackers page.

Owner decisions (2026-11-30):
- **The web service may probe trackers.** The rule "no web code may ever speak BitTorrent" is about P2P/DHT crawling, which stays in the crawler. A tracker handshake is tiny and ordinary traffic.
- **Scheduled checks are optional and enabled by default.**
- **The probe is a protocol handshake.**
  - UDP: the BEP 15 connect request.
  - HTTP(S): a GET of the announce URL with no parameters, where a bencoded dictionary reply means alive.
  - ws/wss: reported as "not checked".
  - No info hash is sent and the host never registers as a peer.

## 1. Probe package: `internal/web/trackercheck` (new)

### `probe.go`

`type Prober struct{ policy *netpolicy.Policy; timeout time.Duration; … }` provides `Probe(ctx, rawURL) Result`.

Behaviour by scheme:
- **udp**
  - Resolve and dial with `net.Dialer{ControlContext: policy.ControlContext}`.
  - Send the 16-byte connect request: protocol id `0x41727101980`, action 0, and a random transaction id.
  - Expect a 16-byte reply with action 0 and the same transaction id. An action-3 error reply also counts as "speaks the protocol".
  - Retry up to three times with growing read deadlines, all inside the per-probe timeout (default 15s).
  - A URL without a port gives `invalid`.
- **http/https**
  - `http.Client` with `Transport{Proxy: nil, DialContext: dialer.DialContext}`. The policy is re-checked on every connection, redirects included, and redirects are capped at 3.
  - Default TLS verification and a generic `User-Agent: magnetico-web/<version>`.
  - The body is read through `io.LimitReader` (64 KiB) and decoded with `bencode.Unmarshal` (`bencode/api.go:140`).
  - A dictionary means `ok`, whatever the HTTP status, because trackers answer a parameter-less announce with a `failure reason`. Anything else is `not_tracker`.
- **ws/wss**: `unsupported`, with no network traffic.

### `Result`

`Result{Outcome, Latency, Detail}`. The outcome is one of:
- `ok`
- `not_tracker`
- `timeout`
- `dns_error`
- `connect_error`
- `refused` (`errors.Is(err, netpolicy.ErrRefused)`)
- `invalid`
- `unsupported`
- `error`

`Detail` is a short classified message, at most 200 characters. It never echoes the URL, because private-tracker passkeys can sit in the path.

### `run.go`

- `Check(ctx, trackers []Tracker, attempts int) []Outcome` probes concurrently: at most 8 at a time, at most 500 trackers, with a whole-run deadline.
- **Retry rounds, so a flaky connection does not mark a working tracker dead.**
  - After the first pass, only the trackers whose outcome is transient are probed again, in later rounds after a pause.
  - Transient outcomes: `timeout`, `dns_error`, `connect_error`, `not_tracker` (a 502 proxy page, for example) and `error`.
  - Deterministic outcomes are never retried: `invalid`, `unsupported`, `refused`.
  - Defaults: 3 attempts per run, with pauses of 30s and then 2m.
  - The first `ok` ends retrying for that tracker. Otherwise the last failure is recorded.
  - The number of attempts is kept with the result.
  - These rounds come on top of the UDP packet retransmits inside one probe.
- Across runs, `consecutive_failures` counts runs in which every attempt failed. That is the "dead for N days" signal for pruning.
- The policy is `netpolicy.Default()`, the IANA non-global list. Production code has no opt-out. Package-internal tests build the `Prober` with `netpolicy.New(Options{AllowNonGlobal: true})` so they can reach loopback fakes.

### `store.go`

- `Load` (trackers LEFT JOIN status).
- `Record(ctx, results)`: one transaction that upserts each row, sets `last_ok_at` on `ok`, increments or resets `consecutive_failures`, and leaves both untouched for `unsupported`.
- `NewestCheck(ctx)` for scheduling.
- `TryRunLock`: a session-level `pg_try_advisory_lock` on a dedicated connection (implemented outside the pool after review; see the report), held for the whole run, so the scheduled job and the CLI never overlap.

### `job.go`

The background job `Run(ctx)`:
- The next run is due at the newest stored `checked_at` plus the interval, so a restart does not re-probe. With no stored rows, the first run comes after about 2 minutes plus jitter.
- After that, it runs every interval ±10%.
- If the lock is busy, the run is skipped.
- Failures are logged once per state change, following the `logOnce` pattern in `internal/ingest/telemetry/housekeeping.go`.
- The job returns when its context is cancelled. Durations are injectable for tests.

### Other code changes
- Add `TrackerCheck` to `internal/advisory/advisory.go` (next free value `7881644658832750195`) and update `advisory_test.go`.
- Update the `internal/netpolicy/netpolicy.go` package doc, which says it covers only DHT and BitTorrent traffic, to mention tracker checks.
- Update the `internal/web/boundary_test.go` comment so it says web code never speaks DHT or the peer wire protocol, with the tracker availability check as the one exception.

## 2. Schema: new web migration

New file `internal/web/webschema/migrations/<UTC ts>__add_tracker_status.go`, modelled on `internal/opstats/migrations/2026_11_29_043454__add_crawler_telemetry.go`:

```sql
CREATE TABLE magnetico_web.tracker_status (
  tracker_id BIGINT PRIMARY KEY REFERENCES magnetico_web.trackers(id) ON DELETE CASCADE,
  checked_at TIMESTAMPTZ NOT NULL,
  outcome TEXT NOT NULL CHECK (outcome IN ('ok','not_tracker','timeout','dns_error','connect_error','refused','invalid','unsupported','error')),
  latency_ms INTEGER CHECK (latency_ms >= 0),
  attempts SMALLINT NOT NULL CHECK (attempts BETWEEN 1 AND 5),
  detail TEXT CHECK (char_length(detail) <= 200),
  last_ok_at TIMESTAMPTZ,
  consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0)
);
```

- Down migration: `DROP TABLE`, with `DataLoss: "tracker check results"`.
- No column may be called `code`: the repocheck admin-SQL rule forbids it.

Files that change with it:
- `checksums.txt`: append one line.
- `internal/web/webschema/expect_test.go`: tables, constraints and indexes.
- `internal/web/webschema/privileges.go`:
  - `webPrivileges` gets `SELECT, INSERT, UPDATE` on `tracker_status`, for the job.
  - `operatorExtra` gets the same, for the CLI.
  - An FK cascade from a tracker `DELETE` runs with owner rights. A test confirms this.
- `internal/e2e/cli/schema_migrations_test.go`: the assertions that expect only the web baseline (around :347, :446, :413-490), following commit `404dfa43`.

## 3. Configuration (`opflags/web.go`)

| Setting | Env | Default | Range |
|---|---|---|---|
| `--tracker-check-enabled` | `MAGNETICO_WEB_TRACKER_CHECK_ENABLED` | `true` | — |
| `--tracker-check-interval` | `MAGNETICO_WEB_TRACKER_CHECK_INTERVAL` | `24h` | 1h–168h |

- The enable switch is a string bool parsed in `check()`, like `RSSV1`/`SchemaAutoMigrate`. The interval is validated with `within(...)`.
- Both need `webEnvs` entries and tests in `opflags/web_test.go`.
- The switch controls only the scheduled job. The CLI is an explicit operator action and always works.
- Wiring in `internal/web/assemble/assemble.go`: if enabled, `srv.AddBackground(job.Run)`. Never `OnStartup`, because a check must not delay or fail startup.

## 4. CLI: `magnetico web tracker check`

- `opflags/web_admin.go`: add `Check WebTrackerCheck` to `WebTrackerCommands`, plus `"tracker check": {}` in `adminCommands`.
  - `--attempts N` (1–5, default 3) uses the same retry rounds as the scheduled job. `--attempts 1` gives a quick single pass.
- `internal/app/web_admin.go`: `case "tracker check"`.
- `internal/web/admincli/trackers.go`: `TrackerCheck(ctx, e)` takes the run lock (busy → `cmdErr("a tracker check is already running")`), probes, records and prints `position\tid\toutcome\tattempts\tlatency\turl`. It prints a progress line to stderr before each retry pause.
- Exit status is 0 when the check completed, even if trackers are dead. It is non-zero only on an operational error.
- The checker is injected through `admincli.Env` so tests can use loopback fakes.
- `web tracker list` output stays unchanged, because scripts may parse it.

## 5. Admin page `/admin/trackers` (still read-only, GET only)

- `internal/web/admin/data/data.go`: `TrackerRow` gains `Outcome *string`, `CheckedAt`, `LastOKAt *time.Time`, `LatencyMS *int32` and `Failures int32`. It reads them with an explicit-column `LEFT JOIN magnetico_web.tracker_status`.
- `internal/web/admin/pages.go` and `internal/web/ui/templates/admin_trackers.html` add columns for status, last check, last success, failure streak and latency:
  - Badges reuse the `ok/warning/error/pending` classes (`admin/format.go:108-130`).
  - "never checked" shows as `pending`.
  - `ok` reached after a retry shows as `ok` with the attempt count. A failure with a streak of 1 shows as `warning`, and a streak of 2 or more as `error`.
  - Times use `readAt`.
- Notices:
  - "Scheduled checks are disabled" when the setting is off. The handler gets the flag.
  - A stale-results warning when the newest check is older than twice the interval. This keeps to AGENTS.md: stale data must say so.

## 6. Docs (spec edits are amendments for the owner to approve)

- `docs/specs/web-v1.md`:
  - §1.2: boundary clarification.
  - §2.3: the two settings.
  - §2.7: grants.
  - §4.10: `tracker check`.
  - §5.3: `tracker_status`.
  - §6: the admin trackers columns.
  - New §8.3.6, "Availability check": probe semantics, outcomes, egress policy, schedule.
  - §14: implementation record.
- `docs/web-deployment.md`: the §1 settings table; the §5 CLI table; the grants block between `<!-- grants:begin/end -->`, which tests execute verbatim; and an egress note (with checks enabled, the web container makes outbound UDP/HTTP(S) to the configured trackers).
- `UPGRADE.md`: the new grants for restricted roles, and the new setting with its default of on.
- `docs/container.md`: the web egress note.
- `docs/projects_differences.md`: the table row and trade-offs about trackers (around :74 and :229), and the last-updated date.
- `docs/wip/74-tracker-availability-report.md` at the end.

## 7. Safety during development (web-v1 §12.13)

- Never run a check against real trackers from the dev VM. Every test uses loopback fakes: `net.ListenPacket("udp","127.0.0.1:0")` and `httptest`.
- Every e2e or test harness that starts the web service sets `MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false`. Otherwise the seeded public list would be probed. The same applies to the dev fixtures and docs in `docs/development.md` and `docs/development-fixtures.md`.
- E2E tests that run `web tracker check` first replace the whole tracker list with loopback URLs.

## Tests

- **trackercheck unit tests** (no database):
  - UDP: ok, wrong transaction id, dropped packets → timeout, action-3 reply, missing port → invalid.
  - HTTP: a bencoded `failure reason` with 400 → ok; HTML 200 → not_tracker; oversize body; slow server → timeout; redirect to loopback under the default policy → refused.
  - ws → unsupported.
  - Under the default policy a loopback UDP target gives `refused`, and the fake receives no packet.
  - Classification of a synthetic `*net.DNSError`.
  - Retry rounds, with injected pauses:
    - a fake that fails the first attempt and then answers → `ok`, attempts 2;
    - always failing → last failure, attempts 3;
    - `refused`/`invalid`/`unsupported` → attempts 1;
    - cancellation during a pause returns promptly.
- **store/job integration** (`pgtest.IntegrationCluster`):
  - upsert, `last_ok_at`, and failure-streak semantics;
  - cascade when a tracker is removed (as the operator role);
  - the runtime role can record;
  - lock contention skips a run;
  - due time computed from stored rows;
  - short injected intervals.
- **opflags**: defaults, environment, range validation, and the CLI parse table (`opflags/web_admin_test.go`).
- **admincli**: `TrackerCheck` with injected fakes, in `admincli_test.go` next to `TestTrackerCommands`.
- **admin**:
  - `data_test.go`: add a restricted-role grant on `tracker_status`.
  - A template render test of the new columns and both notices.
  - `TestAdminRoutesHaveNoMutationControls` still passes.
- **e2e binary** (`internal/e2e/cli/web_test.go`): `web tracker check` with a loopback-only list → `refused` rows recorded, exit 0. Plus the operator/runtime role tests.

## Verification

On the branch:
1. `go build ./... && go build -o magnetico ./cmd/magnetico`
2. `go vet ./... && go vet -tags loadtest,diag ./...`
3. `golangci-lint fmt --diff ./... && golangci-lint run ./...` must report 0 issues.
4. Narrow first: `go test ./internal/web/trackercheck/... ./opflags/...`, then the PostgreSQL packages.
5. Full suite: `MAGNETICO_TEST_REQUIRE_POSTGRES=1 MAGNETICO_TEST_POSTGRES_DSN=… go test -p 3 ./...` on a disposable trust-auth PostgreSQL, as in `docs/testing.md`. Include the migration e2e tests.

Not verified here: probing the real public tracker list, which is forbidden on the dev VM. The owner runs `magnetico web tracker check` in their own environment and checks `/admin/trackers`.

Work is committed in logical commits as the author configured in git. Nothing is pushed and no PR is opened unless asked.
