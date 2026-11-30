# Task 74: tracker availability check (#74), report

**Status:** implemented on `feat/74-tracker-availability` (from `origin/master` `9fd78700`); awaiting the owner's review.
Plan: [`74-tracker-availability-plan.md`](74-tracker-availability-plan.md) (revision 1, approved 2026-11-30). The spec
amendments (`docs/specs/web-v1.md` revision 11, §14.12) were approved by the owner on 2026-11-30, including the check as an
exception to "the web service speaks no BitTorrent" (§1.2).

## 1. What was built

| Part | Where |
|---|---|
| Probe: BEP 15 connect for `udp://` (3 transmissions, waits doubling from 2 s); a parameter-less `GET` for `http(s)://` (no proxy, ≤ 3 redirects, a bencoded dictionary ≤ 64 KiB means a tracker, whatever the status); `ws(s)://` not checked; 15 s per probe; every dial through `netpolicy.Default()` | `internal/web/trackercheck/probe.go` |
| Retry rounds: transient outcomes probed again after 30 s and 2 min (3 attempts by default, at most 5), at most 8 probes at a time and 500 trackers per run | `internal/web/trackercheck/run.go` |
| Result store: upsert of the latest result per tracker, `last_ok_at`, `consecutive_failures` (failed runs; reset by an answer, unchanged by `unsupported`); a tracker removed during a run is skipped; the session try-lock `advisory.TrackerCheck` | `internal/web/trackercheck/store.go` |
| Scheduled job: every interval ± 10 % from the newest stored result (no re-check after a restart), never earlier than 2 min after start, 2 h bound per run, failures logged once per streak without error text | `internal/web/trackercheck/job.go`, wired in `internal/web/assemble/assemble.go` |
| Migration `2026_11_29_231048__add_tracker_status` (table `magnetico_web.tracker_status`, FK `ON DELETE CASCADE`), privileges (runtime and operator: `SELECT, INSERT, UPDATE`), the documented grant block | `internal/web/webschema/…` |
| Settings `MAGNETICO_WEB_TRACKER_CHECK_ENABLED` (default `true`) and `MAGNETICO_WEB_TRACKER_CHECK_INTERVAL` (`24h`, 1h–168h) | `opflags/web.go` |
| `magnetico web tracker check [--attempts N]` | `opflags/web_admin.go`, `internal/app/web_admin.go`, `internal/web/admincli/trackercheck.go` |
| `/admin/trackers`: status, check time, last answer, failed runs, latency; notices for a disabled check, no check yet, stale results | `internal/web/admin/{admin,pages}.go`, `internal/web/admin/data/data.go`, `internal/web/ui/templates/admin_trackers.html` |
| Docs | `docs/specs/web-v1.md` (§1.2, §2.3, §2.7, §4.10, §5.3, §8.3.6, §12.8, §12.13, §14.12), `docs/web-deployment.md` (§1, §4 grants, §5, §9), `docs/container.md`, `docs/operator-statistics.md`, `docs/development-fixtures.md`, `docs/projects_differences.md` (§2 table, §3 diagram, §7.5, date), `UPGRADE.md` |

## 2. Deviations from the plan

1. **CLI output has a seventh column**, the short detail, after the URL: `position id outcome attempts latency url detail`. The URL is no longer the last field, so a script that splits on tabs must take field 6 rather than the last one. Progress and the summary line go to stderr.
2. **Page badges.** `refused` and `invalid` show as an error at once, because they cannot change by themselves. Any other failure is a warning after one failed run and an error after two or more consecutive failed runs. The columns are named "Last answer" and "Failed runs". The plan's stale notice is joined by two more: "No availability check has run yet" and "the scheduled check is turned off".
3. **Run bound.** There is no separate whole-run deadline in the runner. A run is bounded by the per-probe timeout, the fixed rounds and the 500-tracker cap. The scheduled job adds a 2 h bound. The CLI stops on Ctrl+C or SIGTERM, and nothing is recorded then.
4. `TrackerCheckOn` is the parsed switch, so the zero value of an options literal that skips validation runs **no** scheduled check. Code paths that construct options by hand therefore never probe.
5. The job re-reads the stored results after every wait, with one jittered interval per cycle (`ce3aa6e1`). The first
   version ran a check after a failed read of the schedule even when the last check was recent, and it did not notice
   a `web tracker check` run during its wait. A run that fails before it probes is retried after 10 min and does not
   count as a run; a run that probed counts even when its results cannot be stored (review follow-up), so a database
   that refuses writes does not make the job probe every tracker every few minutes.
6. Added beyond the plan:
   - the trackers row of `docs/operator-statistics.md`;
   - an outbound-traffic note in `docs/container.md`;
   - the schema-migration e2e tests now follow the release's web migrations (`laterIDs`) instead of assuming the baseline alone;
   - the RC2 adoption unit test accepts the objects of later migrations.
7. **Review follow-up** (owner-approved amendment of web-v1 §8.3.6, 2026-11-30):
   - HTTP: `?` is added when the URL has no query, because opentracker answers without it with an HTML page; exactly one
     bencoded dictionary followed only by white space is an answer, whatever the key order, and the nesting is bounded.
   - UDP: the first IPv6 and the first IPv4 address the egress policy allows are tried, one transaction id per
     transmission, a port outside 1–65535 or a non-ASCII host is `invalid`, and cancellation ends a probe at once.
   - Minor follow-ups: TLS failures are `connect_error` with fixed details, sub-millisecond latency is stored as 1 ms,
     the empty-list note goes to stderr, `--help` lists all seven columns, a non-positive interval schedules nothing,
     the "never checked" notice points to the log, and the test-only exports `Outcomes`/`Failure` are gone.
   - Store: the run lock is held on a dedicated connection outside the request pool (the plan said a pooled one), and
     `Record` takes `advisory.TrackersWrite` first, so a removal in progress cannot roll back a whole run.
   - Job: each kind of failure warns once; a stored result more than 5 min in the future is ignored for scheduling.
   - `ci/image-smoke.sh` and the 09B browser harness start the web service with the check off; the boundary test also
     forbids `metadata` (the peer-wire handshake).
8. **Owner review before merge** (2026-11-30; architecture, scope and the §8.3.6 amendments accepted):
   - Run lock loss: `Store.Lock` returns a `RunLock` whose context ends with `ErrLockLost` when a ping of the lock's
     session (every 30 s) fails, and results are written on that session, so a run whose session ended cannot record
     even before the ping notices. Regression tests terminate the lock's backend in PostgreSQL.
   - Scheduling race: the job reads the due time again once it holds the lock and skips a run that is no longer due.
   - Probe contract: announce parameters (`info_hash`, `peer_id`, `port`, …) are removed from the stored URL's query
     and from redirect targets; the path and other components (a passkey) are kept. The detail is classified text
     only: a tracker's failure reason or BEP 15 error message is no longer stored, since it may echo a passkey.
   - Second pass: releasing the lock is bounded by 2 s and cancels a session check in progress, so a run stops within
     the 5 s background shutdown budget when PostgreSQL does not answer (tested through a TCP proxy that stops
     forwarding); redirects carry no `Referer`; a session lost while the results are written is reported as an unknown
     outcome, not as "nothing recorded".

## 3. Verification

All runs were made in the worktree against a disposable PostgreSQL 17 container (trust authentication, loopback).

- `go build ./...`, `go vet ./...`, `go vet -tags loadtest,diag ./...`, `go vet -tags schemamig_synthetic ./internal/web/webschema/...`: passed.
- `golangci-lint fmt --diff ./... && golangci-lint run ./...`: 0 issues.
- Targeted runs during development (all passed):
  - `internal/web/trackercheck`, also with `-race`;
  - `internal/web/webschema/...`, `internal/advisory`, `opflags`;
  - `internal/web/admincli` (`TestTracker*`), `internal/web/admin/...`, `internal/repocheck`, `internal/web` (boundary);
  - `internal/e2e/cli`: `TestWebAdminBinary*` and every test of `schema_migrations_test.go`.
- Full suite: see §3.1.

### 3.1 Full suite

`sh ci/go-test.sh test -p 3 -count=1 -timeout 20m ./...` (with `MAGNETICO_TEST_REQUIRE_POSTGRES=1`), then
`go run ./ci/skipcensus --allow ci/skip-allowlist.txt`: exit 0; **4008 passed, 0 failed, 28 skipped (0 unexpected)**.

That run started before the scheduling fix (`ce3aa6e1`) and the last documentation edits, so these were run again on the
final tree:
- `internal/repocheck`, `internal/web/...`, `opflags`, `internal/advisory` (`-p 3`): passed;
- `internal/web/trackercheck` with `-race`: passed;
- `internal/e2e/cli` `TestWebAdminBinary*`: passed;
- golangci-lint: 0 issues.

### 3.2 Tests added

- **Probe** (loopback fakes only):
  - UDP: answered, a lost datagram retransmitted, an error response, silence (3 transmissions, bounded by the timeout), foreign replies, a closed port, a missing port.
  - HTTP: a `failure reason` with status 400, an `interval` reply, trailing bytes, HTML, a bencoded list, an empty body, an oversize body, a slow server, a redirect to a denied address, a redirect loop.
  - `ws(s)` is not checked. The production policy refuses loopback UDP and HTTP targets, and the fakes receive nothing. Error classification never echoes the URL, and the detail text is printable and clipped.
- **Runner:** only transient outcomes are retried; the attempt counts and the pause sequence; `--attempts 1`; cancellation during a pause; the 500-tracker cap.
- **Store and job** (PostgreSQL):
  - recording as a role holding only the documented runtime grants;
  - streak semantics, and NULL latency and detail;
  - cascade on removal by a role without `DELETE` on `tracker_status`, and a removed tracker skipped during a run;
  - lock exclusivity;
  - scheduling from the newest result, the last run and the minimum wait;
  - the job running, recording and stopping;
  - a run skipped while another check holds the lock.
- **Options:** defaults, limits, the switch from flag, environment and file, and the CLI grammar of `tracker check`.
- **admincli:** output lines, retries, the progress note, the recorded streaks, refusal while another check runs.
- **Admin:** the badges and columns per outcome, the three notices, and the template; the data join through the restricted role.
- **Real binary:** `web tracker check` as the documented operator role over a loopback-only list. Every tracker is `refused` or `unsupported`, results are recorded, the exit status is 0, and no datagram reaches the fake.

## 4. Not verified

- **The real public trackers were never probed.** web-v1 §12.13 forbids public BitTorrent traffic from the development machine. Whether each seeded tracker answers, and how real trackers answer a parameter-less HTTP announce, is for the owner to see with `magnetico web tracker check` (or the scheduled check) in their own environment.
- No real-browser check of the changed `/admin/trackers` page. The page was rendered in tests only.
- No CI pipeline run.
- The opt-in container mode of the load harness (`MAGNETICO_BENCH_IMAGE`) now passes `MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false` to the image. An image built before this change rejects that unknown variable, so that mode needs an image that contains this change.
