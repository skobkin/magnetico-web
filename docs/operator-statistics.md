# Operating the ingest statistics and the administrator section

This is the operator's guide to what the dashboard shows, what it cannot show, and the crawler credentials behind it. The contract is [`docs/specs/statistics-v1.md`](specs/statistics-v1.md); the deployment grants are in [`docs/web-deployment.md`](web-deployment.md).

## What is collected, and where it is read

The `ingest` service counts what it does (requests, records, bytes, outcomes, existence checks, authentication, processing) in memory and writes hourly, daily and monthly totals into the schema `magnetico_stats` of the same PostgreSQL database, once a minute. It also publishes a heartbeat every 10 seconds and, on one elected instance, samples the queue (every 10 s) and the storage sizes (every 5 min). Nothing about a torrent, a payload or a credential is stored. The `web` service reads these tables (read-only) for the section **Admin** (visible to administrators only):

| Page | Shows |
|---|---|
| Overview (`/admin`) | ingest instances; registered, enabled and recently active crawlers; rolling rates (records, new torrents, submit and existence requests, authentication lookups, cache hit rate, busy refusals and storage failures); queue and quota; storage; account counts including disabled users; the charts (throughput as grouped bars, outcomes as stacked bars, queue, traffic and efficiency, storage) by day, month and year |
| Crawlers | every registered crawler, including those that never connected and disabled ones, with last seen, last address, last submit, its totals, its telemetry state and reported version |
| A crawler (`/admin/crawlers/<id>`) | a summary line and three views (`?view=overview`, the default, `charts` and `details`): headline values and the hash pipeline, the charts per group, and its registry and activity with the telemetry the crawler reports itself (#72): state, receipt diagnostics, version and configuration, current values (see "Crawler telemetry" below) |
| Quarantine | what the ingest queue set aside as permanently invalid: reason, attempts, size, age (never the payload or the hash) |
| Users, Invitations, Trackers | listings and, for an account, its page with tokens and invitations; no password, no token, no invitation code; each tracker with its latest availability check (status with the detail as a tooltip, check time, last answer, consecutive failed runs, latency; a first failed run is a warning, two or more an error, [`web-deployment.md`](web-deployment.md) §9) |

The statistics are read-only. From 0.9.0 an administrator can also manage things from these pages: disable or enable an account, issue a password link, revoke its API or RSS tokens, add or revoke invitations; add a crawler, rotate its token, disable or enable it; add, edit, remove and check trackers. The command line (`magnetico web user …`, `magnetico web tracker …`, `magnetico ingest crawler …`) does the same and more (roles, passwords). With a restricted web role, tracker and crawler changes need the optional grants of [`web-deployment.md`](web-deployment.md) §4.

The **Status** card on the overview shows the application version of the running web process. It displays the version from `magnetico --version`, including `dev` for an unstamped build.

## Diagnostics

The overview (`/admin`) also shows **administrator diagnostics**: small read-only checks of the instance, run when that page is requested. They are independent of the statistics and never affect them. A problem that is found appears as a notice at the top of the page; a check that fails to run is logged and skipped. There is currently one check, `smtp-unconfigured`: SMTP is not configured, so users cannot verify their addresses or reset their passwords by email ([`docs/web-deployment.md`](web-deployment.md) §8). A notice can be dismissed. The dismissal is remembered **per browser** (it needs JavaScript), not on the server, so other browsers and other administrators still see it.

## Setting it up

1. `magnetico migrate stats-schema-init` once (idempotent, uses the default account like the other `*-schema-init` commands). Without it `ingest` and `web` still start; the dashboard says "statistics schema not initialised".
2. Only if `web` runs as the optional restricted runtime role: give it the read grants of [`docs/web-deployment.md`](web-deployment.md) §4 (statistics tables, column-level on the crawler registry and the quarantine). Without them only the affected pages say what is missing. The default single account needs no grant.
3. Register crawlers (below).

`MAGNETICO_INGEST_STATS_DISABLED=true` is the kill switch: no writer and none of its three database connections. The statistics use three PostgreSQL connections per `ingest` process (flush, heartbeat, sampler); count them in `max_connections`.

## Reading the numbers

**Received, acknowledged, enqueued, duplicates, settled.** A crawler sends records; every record in a valid request is *received*. Admission answers each one *acknowledged* (the 202) — either *enqueued* (a new row) or a *duplicate* (already pending) — or *refused* (queue full, storage error). The consumer then turns queue rows into torrents and *settles* each row as *stored new*, *stored existing* or *quarantined*. Therefore:

- **Backlog versus duplicate traffic.** A growing queue while `enqueued` exceeds `settled` is a **backlog**: the consumer is slower than admission. A high `duplicates` share with a flat queue is **duplicate traffic**: several crawlers discover the same torrents, which is normal and costs only the admission check.
- **Received minus acknowledged minus refused equals the records in flight** at every instant and zero when nothing is running. A small non-zero residual in one hour bucket is an admission that crossed the hour boundary; it cancels in the neighbouring bucket. After a crash the lost in-flight records stay as a residual of that period.
- **Existing versus new.** "Stored existing" includes torrents created by an earlier attempt whose row deletion failed; the separate line `torrents created` is the exact creation count.

**Stale, unavailable, missing and zero are four different things.**

| Shown | Means |
|---|---|
| a value | measured and fresh |
| **stale** (with its age) | the last good value; the sampler or the heartbeat is late |
| **unavailable** | no usable value (never rendered as zero) |
| a **gap** in a chart | no observation for that period (the process was not running, or it was not recorded) |
| a zero | measured zero (the process was observing and nothing happened) |

The queue, the storage figures and the instances have separate ages: a failed queue sample does not make an instance look down.

**Partial buckets.** The current hour, and any hour or day during which the service was not running the whole time, is marked partial: its count is what was observed, and rates are computed over the observed time (**coverage**), not over the nominal hour.

**Approximate counts.** The indexed-torrent count is the planner's estimate and lags after bulk imports until autovacuum or `ANALYZE`; it is always labelled approximate. If counting a very large queue exceeds its budget, the queue row count falls back to an estimate and the oldest age to the lowest-id row, both flagged; queue **bytes** are never estimated, and **quota use** (exact, kept by the database) stays available.

**Quota.** Quota use is the queue plus the quarantine, because quarantined payloads count toward the queue limit until an operator acts; a full quarantine is a reason for `queue full` refusals.

**Crawler activity.** *Recently active* means: the crawler is enabled and the statistics last saw an authenticated request from it within the last **15 minutes**. The statistics are persisted once a minute, so the figure can lag by about that much, and the cached page adds up to ten seconds. The Crawlers page tells four situations apart: **active**, **inactive** (connected before, not recently), **never connected** (no request recorded) and **disabled** (refused with 401, whatever its history); when the statistics cannot be read the activity of an enabled crawler is **activity unavailable**, never "never connected". The registry counts are capped at 10,000 (shown as "10,000+") so their cost does not depend on the registered count.

**Charts.** Every chart axis, tick and legend time is UTC whatever the browser's time zone is. The throughput chart draws grouped bars and opens with *enqueued* and *settled* visible (they show a backlog growing); *received* and *acknowledged* are one click away in the legend. The outcome chart stacks the mutually exclusive settlements. In a stacked chart (outcomes, storage) the legend shows each series' own value, not the height it is drawn at, and hiding a series in the legend restacks the others so none floats over a gap. Under each chart a caption says when the data was read, and that it is the last known state when a refresh failed. Buckets that rest on estimated queue counts, on an incomplete storage breakdown (a measure was unavailable: no stack is drawn), on a mismatch of the storage categories, or on a reconciliation that could not run are listed under the chart and marked in its text. Quota use in history is the utilisation recorded with the quota in force when each sample was taken, so changing the configured quota never rewrites old buckets.

**Several `ingest` instances.** Event counts are summed. Queue, quota and storage figures describe the one database and are shown once, never summed. The dashboard lists any instance left out of a rate (not fresh, or too young for the window).

## Crawler telemetry

Each crawler reports its own operational counters and gauges to ingest once per interval (default 60 s;
`docs/crawler.md`), and ingest stores them per crawler in six tables of `magnetico_stats`: one-minute rows kept 30
days, five-minute rows kept 365 days, hourly rows kept indefinitely (about 155 MiB per crawler in steady state plus
9 MiB per year), with only the latest version and configuration. The contract is
[`docs/specs/crawler-telemetry-v1.md`](specs/crawler-telemetry-v1.md).

**Telemetry state** (on the list and the crawler page), first match wins: *unavailable* (the telemetry tables
cannot be read, or the statistics schema is pending or unavailable), *no telemetry* (the crawler never reported,
for example an older release), *stopped* (its newest report was the final one of a graceful shutdown), *reporting*
(a report within two intervals plus 30 s), *stale* (within 15 minutes) and *not reporting*. Ages use the database
clock, so the web host's clock plays no part; a crawler clock that is off by more than 5 s is shown, and changes
nothing else.

**The crawler page** has a summary line under the crawler's name (activity, last seen, telemetry state, uptime,
version, last address) and three views, chosen by `?view=` (any other value, or any other parameter, is `400`).
The *overview*, the default, shows the headline values (the rates of the newest usable minute and the last gauges,
a dash meaning not measured, each with a line of the last hour behind it) and the **pipeline**: the steps a hash
passes (DHT results, admitted by the precheck, retrieval started, metadata retrieved, appended to the queue,
acknowledged) with their counts over the last hour, day or week, each one's share of the step before and what left
the flow on the way. The steps are not strictly conserved (DHT results include repeats, some records are still in
flight); only the precheck's own counts add up exactly. *Charts* has one collapsible chart group per area (the
browser remembers which are collapsed). *Details* has the registry and activity, the telemetry state with the
receipt diagnostics, the version and configuration and the current values by group.

**Charts.** Ranges hour and day use minute rows, week five-minute rows, month and year hourly rows; each range ends
at a chosen time and moves back as far as its rows are kept. Counters are drawn as **rates per second over the
observed report intervals**: a report's counts belong to the minute it was received in, with the time it covers,
so a rate is exact over longer ranges but a single bucket can describe an interval that began before it. Gauges
are means of the samples taken (the text below each chart gives the minimum and maximum). A bucket without a stored
report is a gap, never zero. Notes under a chart mark buckets that are still **open**, that hold a report which
**spans a gap** (a lost or refused report: its counts are in the next stored report's bucket, never spread over
the missing minutes), that had **multiple sessions** (rates and gauges hidden, counts kept), **sparse samples**, a
**saturated** sum, or in which a **session started** (a crawler restart). A solid vertical line marks a bucket in
which a session started and a dashed one a report that spans a gap (a bucket with both shows the session start);
the text table below each chart lists both notes too. Saturation and queue fill are measured against the *current*
limit, since no configuration history is kept.

**Problem badge.** A group's heading names the problems of the range shown ("N problems in this range: ..."), also
while the group is collapsed: UDP read and write errors; failed and dropped precheck requests and results; retrieval
drops at a full local queue; invalid, too large, failed, dropped and refused records; failed checkpoints; retryable,
ambiguous, unauthorised and unrecognised delivery failures, guard trips and outages; failed telemetry sends. The
leech limit and the egress filter doing their work are not problems, and a gap is neither a problem nor zero. A group
whose data cannot be read says "Data unavailable" there instead, and data served from the last known state says "last
known data" there too, so a collapsed group never looks healthier than it is.

**Several sessions.** A bucket with reports of more than one crawler process is marked: after a restart this hides
about one minute (and that hour's hourly rates), which is expected. If it happens all the time, more than one
process is using the same crawler credential; the receipt diagnostics (sessions started, refused sessions) help
tell the two apart. Ingest admits at most 4 live and 64 retained sessions per crawler: a crash loop beyond that is
refused (counted) until old sessions expire after 48 hours, while delivery continues.

**Receipt diagnostics** count what ingest did with the crawler's reports: stored, duplicate (resent), stale
(reordered), rebaselined (the first report of a session it cannot bound, a report after a gap longer than
`max(5 × interval, 15 min)`, or a counter that went backwards), after the end of a session, missing (sequence
numbers that never arrived), refused (session limits) and rate limited (more than 16 per minute).

**Operation.** Telemetry needs no setup beyond the statistics schema, which ingest migrates at start
(`2026_11_29_043454__add_crawler_telemetry`). The kill switch `MAGNETICO_INGEST_STATS_DISABLED=true` disables it
too. Telemetry uses its own three connections per `ingest` process (two for reports, one for the housekeeping
that prunes expired rows every 10 minutes); count them in `max_connections`. A missing telemetry grant, or a
failing telemetry write, disables only telemetry and never the ingest statistics or ingestion.

## Crawler credentials

Each crawler has exactly one credential, `mgc_` followed by 43 characters, generated by the server. Only its SHA-256 digest is stored. The token is shown **once**, by `add` and `rotate-token`, and cannot be recovered.

```
magnetico ingest crawler add <name>          # registers and prints the id, the name and the token
magnetico ingest crawler list                # id, name, enabled, created, rotated, disabled — never a token
magnetico ingest crawler rotate-token <name> # replaces the token; the old one stops working
magnetico ingest crawler disable <name>      # the crawler is refused (401)
magnetico ingest crawler enable <name>
```

The crawler receives its token in `MAGNETICO_CRAWL_INGEST_TOKEN`. Names are 1–64 characters (`A–Z a–z 0–9 . _ -`, starting alphanumeric) and unique ignoring case.

**The 60-second delay.** A running `ingest` keeps a positive authentication result for exactly 60 seconds from the moment it asked the database, never extended by use. Consequently `rotate-token` and `disable` take effect on every running instance **within 60 seconds** (the commands print this); a new or newly enabled credential works at once. During that window the old token still authenticates. If the database is unavailable, an uncached credential gets `503` (a crawler retries), never `401`.

**A flood of invalid tokens** cannot exhaust the database: lookups are limited to 8 at a time with immediate `503 busy` beyond the bounds. Forged tokens may use only a share of those bounds, so a crawler that has authenticated before is still re-validated every 60 seconds during a flood (measured with a 90 s flood of ten million forged requests: no legitimate request failed); a brand-new credential used for the first time during a flood can still get `503 busy` and retries.

**Long open transactions.** Any transaction left open on the database — a forgotten session, a stuck backup job — pins PostgreSQL's vacuum horizon. At production-like rates this raised admission latency by about a millisecond in the measurements (`docs/wip/09A-pre-rc-qualification-report.md`, section 8) and let the hot `magnetico_ingest.usage` row and the queue bloat; it is **not** a property of the statistics (an unrelated idle transaction produced identical numbers) and the statistics themselves tolerate their tables being locked: admission and processing are unaffected, and after the lock is released the persisted totals catch up within one flush tick (about 30 s measured after five minutes of lock).

## When something looks wrong

| Symptom | Likely cause |
|---|---|
| "statistics schema not initialised" | run `migrate stats-schema-init`; ingestion is unaffected meanwhile |
| statistics **pending** ("being upgraded by ingest") | the statistics schema has schema migrations that ingest of this release applies at start (or awaits its one-time adoption after an upgrade from 0.8.0-rc2): start or update ingest; the page shows the data again within a minute, without a web restart. With `MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=false`, run `magnetico migrate schema up --schema magnetico_stats` |
| "cannot be read by this version" | the statistics schema was migrated by a newer release (or a published migration was changed): update the web service; a schema is never downgraded |
| Overview shows the instance **stale** or **unavailable** | the `ingest` process stopped or cannot reach PostgreSQL; check its log (one line per state change) |
| Crawlers page: "ingest schema … not compatible" | an older development `magnetico_ingest` without the registry: reinitialise it as in `UPGRADE.md` (only that schema is dropped) |
| Crawlers page: privileges named | the `web` role lacks the column grants in `docs/web-deployment.md` |
| a crawler is rejected with 401 right after `add` | the token was copied wrongly, or the crawler uses the removed shared variable `MAGNETICO_INGEST_TOKEN`; the service refuses to start with that variable set |
| Queue and storage figures frozen as "up" or shown unavailable after a clock correction on the `ingest` host | an `ingest` clock that was far ahead for a while: since this version a shared sample from a clock ahead of the writer is refused and a pinned marker heals by itself; keep the host clock synchronised (the dashboard shows a source far in the future as unavailable) |
| crawler page: telemetry *unavailable*, privileges named | the `web` role lacks `SELECT` on the telemetry tables: run the grants of `docs/web-deployment.md` again after the telemetry migration (or set the default privileges in advance) |
| crawler page: *no telemetry* although the crawler runs | an older crawler, `MAGNETICO_CRAWL_TELEMETRY_DISABLED=true`, or an older ingest (the crawler logs one warning per hour and pauses) |
| crawler page: *not reporting* | the crawler stopped without its final report, or its reports fail (its log names the HTTP status); delivery is not affected |
| `ingest` refuses to start naming a missing table or privilege | the ingest schema is incomplete or the role lacks `SELECT` on the registry; nothing is repaired automatically |

The statistics never repair, downgrade or delete anything on their own (the schema is upgraded only by its versioned schema migrations, which ingest applies at start), and nothing removes old aggregates in 0.8.0: the measured growth is about 8 MiB per year.
