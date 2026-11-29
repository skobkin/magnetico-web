# Crawler telemetry v1: technical specification (draft)

**Status:** DRAFT revision 1 for owner review. Issue: #72 (target 0.8.0). Nothing here may be implemented until the
owner approves it. The implementation plan is [`11-crawler-telemetry-plan.md`](11-crawler-telemetry-plan.md). After
approval, this document becomes the normative contract `docs/specs/crawler-telemetry-v1.md`, and the amendments of
§13 are applied to the existing contracts in the same change.

**Inputs.** This draft is based on:

- issue #72 and the decisions the owner approved for this specification (listed as **A1–A13** below);
- `AGENTS.md`;
- [`statistics-v1.md`](../specs/statistics-v1.md) and [`crawler-ingest-delivery-v1.md`](../specs/crawler-ingest-delivery-v1.md);
- the #73 schema migration mechanism ([plan](10-automatic-schema-migrations-plan.md), `internal/schemamig`,
  `internal/opstats/migrations`);
- the crawler code on `master` at `63b2585c`. This means `internal/crawler` (`Counters`, the #70 summary line),
  `metadata.RetrievalStats`, `crawlqueue.Stats`, `netpolicy.Policy.Counts`, `dht/mainline` and `stats/` (the
  upstream Prometheus counters, which are not exposed).

Where this draft needs a choice that A1–A13 do not settle, it gives a recommendation. Each such choice is listed with
its trade-offs in §14 (**U1–U14**). The recommendation is never presented as decided.

## 0. Approved decisions (owner, for this specification)

| # | Decision |
|---|---|
| A1 | `POST /api/ingest/v1/telemetry`, JSON body, existing per-crawler Bearer authentication |
| A2 | Configurable reporting interval, default 60 s |
| A3 | Best-effort asynchronous delivery; no persistent telemetry queue on the crawler |
| A4 | Each report carries a process-session UUID, a report sequence number and monotonic counters |
| A5 | Reports are deduplicated; restarts and missing samples are handled; historical samples are never fabricated, and accumulated counters are never distributed across missing intervals |
| A6 | Typed PostgreSQL columns in `magnetico_stats` |
| A7 | Retention: one-minute samples 30 days, five-minute aggregates 365 days, hourly aggregates indefinitely |
| A8 | Counter deltas aggregate by summation; gauges by min / avg / max |
| A9 | Chart resolution: minute for the hour and day ranges, five minutes for the week, hourly for month and year |
| A10 | Only the latest non-secret crawler configuration and version is stored, with no history |
| A11 | Disabled or unavailable statistics never interfere with crawling or ingestion |
| A12 | No torrent content, info hashes, peer addresses or secrets in telemetry |
| A13 | The schema change uses the versioned schema migrations of #73 |

The issue's own constraints also apply. Telemetry is independent of the local summary logging (#70). It handles
counter resets, repeated reports, unavailable ingest instances and missing observations. Historical statistics survive
crawler restarts, ingest restarts and upgrades.

## 1. Scope and non-goals

In scope:

- the crawler collects operational counters and gauges in memory and reports them once per interval to ingest;
- ingest validates, deduplicates and converts the reports into per-crawler time series in `magnetico_stats`, and
  prunes expired resolutions;
- the web service shows current values, history, version and configuration on a new read-only page per crawler
  (`/admin/crawlers/{id}`).

Out of scope:

- a `/metrics` or Prometheus listener (crawler-ingest-delivery-v1 O-11 stays deferred);
- the upstream `stats/` Prometheus singleton, which stays as it is and is not exposed;
- alerting, exporters and live updating;
- configuration history (A10) and any telemetry about individual torrents, peers or nodes (A12);
- a crawler-side database connection.

## 2. Architecture

```
crawl process                                                    ingest process
 counters (atomics, existing + new)  ─┐
 1 Hz gauge sampler (leech, precheck) ├─► collector ─► reporter ─HTTPS─► POST /api/ingest/v1/telemetry
 runtime/metrics, getrusage, /proc   ─┘   (every interval,  (one in flight,      │ auth (same authenticator)
                                           monotonic timer)   no queue, drop      │ strict decode + validate
                                                              on failure)         ▼
                                                                         telemetry store (own 2-conn pool)
                                                                          one transaction per report:
                                                                          session row FOR UPDATE → dedupe →
                                                                          delta → upsert minute, 5 min, hour
                                                                          → upsert latest row → COMMIT → 202
                                                                                   │
                                                          housekeeping (≤ every 10 min): prune expired rows
web  ─► /admin/crawlers/{id} ─► cached read model (60 s) ─► SELECT from the telemetry tables
```

The telemetry path shares no goroutine, channel, lock, connection or concurrency slot with the crawler's metadata
delivery or with ingest's admission and existence paths. It shares only the authenticator and the HTTP listener on
the ingest side, and only the HTTP transport (connection reuse) on the crawler side (§7, §9).

## 3. Protocol: `POST /api/ingest/v1/telemetry`

### 3.1 Request

- **Method and path:** `POST /api/ingest/v1/telemetry`. Other methods get `405`.
- **Authentication:** `Authorization: Bearer <crawler token>`, the same authenticator, cache, bounds and reserved
  lane as the delivery endpoints (crawler-ingest-delivery-v1 §5). Identity comes only from the credential. The check
  order is the same as for delivery: method, then authentication, then content type. The body is not read before
  authentication succeeds.
- **Content type:** `application/json`. Anything else gets `415`.
- **Body limit:** 16 KiB (`http.MaxBytesReader`). A v1 report is about 4 KiB.
- **Decoding:** strict, as for records. Unknown fields, trailing data, duplicate keys, a missing required field and a
  value of the wrong JSON type are all errors.

```json
{
  "v": 1,
  "session_id": "4f0c…-…",            // UUIDv4, random per crawler process (A4)
  "seq": 17,                          // 1, 2, 3 … per session; never reused within a session
  "uptime_ms": 1020345,               // monotonic time since process start
  "interval_ms": 60000,               // monotonic time covered by this report (since the previous report was built)
  "sent_at": 1764400000123,           // crawler wall clock, Unix ms; diagnostic only (clock skew), never a bucket key
  "final": false,                     // true only on the last report of a graceful shutdown
  "build":   { "version": "0.8.0", "commit": "63b2585c…", "go": "go1.27.4", "os": "linux", "arch": "amd64" },
  "config":  { "leech_max_active": 32, "leech_deadline_s": 600, … },             // §4.9, numbers and booleans only
  "counters":{ "dht_results": 123456, "retrieval_succeeded": 5012, … },          // §4, cumulative since process start
  "gauges":  { "leech_active": {"last": 30, "min": 12, "max": 32, "sum": 1710, "n": 60}, … }   // §4
}
```

The comments are explanatory and are not part of the format. Every counter and gauge of §4 is a required key, except
the gauges marked *optional*. An optional gauge is sent as `null` when the platform cannot measure it, for example RSS
outside Linux. There is no label, map with free keys, free text or nested array anywhere in the format.

**Validation (all-or-nothing; a failure stores nothing):**

- `v = 1`. Another value gets `400 unsupported_version`.
- `session_id` is a canonical lowercase UUIDv4.
- `1 ≤ seq ≤ 2^62`.
- `0 ≤ uptime_ms`, `0 < interval_ms ≤ uptime_ms`, and `interval_ms ≤ 26 h`.
- Every counter is an integer with `0 ≤ c ≤ 2^62`.
- Every gauge has integers with `n ≥ 1`, `min ≤ last ≤ max`, and `min·n ≤ sum ≤ max·n`.
- `config` values are within the crawler's own accepted ranges (`opflags`), and `log_level` is an enum (§4.9).
- `build` strings match fixed grammars (§4.9).

Any other failure gets `400 invalid_report`. The response never says which field failed. This is the same rule as
for records, and it avoids reflecting crawler content in errors.

### 3.2 Responses

| Status | Body / code | Meaning; crawler action |
|---|---|---|
| `202` | `{"result":"stored"\|"duplicate"\|"stale"\|"rebaselined"}`, informational | Accepted (§5). The crawler does not need to parse the body; it may log the result at debug level |
| `400` | `invalid_report`, `unsupported_version`, `invalid_request` | Not retried. The crawler logs once per hour (throttled) and pauses telemetry for 1 h (§7.3) |
| `401` | `unauthorized`, with `WWW-Authenticate: Bearer` | Logged throttled, like delivery's `401`. The report is dropped |
| `404`, `405` | (an older ingest without the endpoint) | One warning ("ingest does not support telemetry; retrying in 1 h"), then a 1 h pause |
| `413` | `payload_too_large` | Like `400` |
| `415` | | Like `400` |
| `503` | `busy`, `storage_unavailable`, `telemetry_unavailable`, with `Retry-After` | The report is dropped. The next report waits for `Retry-After`, bounded to [interval, 15 min] |
| `500`, timeout, reset, other | | The report is dropped; the next tick sends a new report |

The error body is the delivery contract's `{"error":{"code":"…","retryable":…}}`. It never contains report values,
tokens or driver text.

`telemetry_unavailable` means ingest is up but cannot store telemetry. That happens when:

- the statistics kill switch `MAGNETICO_INGEST_STATS_DISABLED=true` is set;
- `magnetico_stats` is absent or not up to date (pending or unavailable migrations, statistics-v1 §6);
- the telemetry tables lack privileges;
- the telemetry store has failed and is in its backoff.

The response carries `Retry-After: 600` when the state is configured (disabled, absent) and `60` when it is
transient. It is never a `401`, and it never affects delivery (A11).

### 3.3 Server limits

- At most **4** concurrent telemetry handlers (`DefaultTelemetrySlots`). The slots are separate from the 8 submit
  and 64 exists slots. A fifth concurrent request gets `503 busy` at once.
- One transaction per report, with a **5 s** deadline, on a dedicated pool of at most **2** connections (§6.6).
- Per crawler, at most **4 live sessions** (§5.4). A report from a fifth concurrent session gets `202`
  `"rebaselined"` and is not stored: it is counted in `reports_refused_sessions`.

A crawler with a correct interval sends one request per interval. The load is bounded by the registry (number of
crawlers) and by the minimum interval of 15 s (§7.1). It is never bounded by DHT traffic.

## 4. Metric inventory and semantics

**Counters** are monotone `uint64` totals since the start of the crawler process (the session). They are never
reset within a session, and the crawler saturates them at 2^62. Ingest stores **deltas** between consecutive reports
of a session (§5).

**Gauges** are instantaneous values. For each gauge, a report carries `last`, `min`, `max`, `sum` and `n` over the
report's interval:

- A gauge marked **(1 Hz)** is sampled by the crawler every second on the monotonic clock, so `n` is about the
  interval in seconds.
- Every other gauge is sampled once when the report is built (`n = 1`, all five values equal).

The mean of a gauge over any period is `Σsum ÷ Σn`; nothing averages averages. A gauge is never summed across time.

"New" marks instrumentation that does not exist on `master` and is added by this work (plan step 2). Every other
metric already exists in the code named in the Source column, and telemetry reads it without changing its meaning.
The local summary line (#70) keeps its format and schedule. Telemetry reads the same atomics independently.

### 4.1 DHT activity

| Key | Kind | Source | Definition |
|---|---|---|---|
| `dht_results` | counter | **new**, `Pipeline.Offer` | info-hash results handed by the DHT event loop to the pipeline (accepted or dropped) |
| `dht_messages_received` | counter | **new**, `mainline.Transport` | KRPC messages decoded from the UDP socket |
| `dht_messages_sent` | counter | **new**, `mainline.Transport` | KRPC messages written to the UDP socket |
| `dht_udp_read_errors` | counter | **new** atomic next to `stats.IncUDPError(false)` | socket read errors |
| `dht_udp_write_errors` | counter | **new** atomic next to `stats.IncUDPError(true)` | socket write errors |
| `dht_bootstraps` | counter | **new** atomic next to `stats.IncBootstrap` | bootstrap rounds |
| `dht_rt_clearings` | counter | **new** atomic next to `stats.IncRtClearing` | routing-table clearings |
| `dht_routing_table_nodes` | gauge | **new** accessor (under the table's lock) | nodes in the routing tables of all indexers, summed |

The upstream Prometheus counters stay. The new atomics are incremented at the same call sites, so the two cannot
disagree about the event. The `go stats.GetInstance()…` goroutines are not touched.

### 4.2 Existence prechecks

| Key | Kind | Source | Definition |
|---|---|---|---|
| `precheck_requests` | counter | `PrecheckRequests` | `/exists` requests sent |
| `precheck_hashes` | counter | **new** | hashes sent in those requests |
| `precheck_existing` | counter | `PrecheckExisting` | hashes classified as stored (skipped) |
| `precheck_missing` | counter | **new** | hashes classified as missing (admitted for retrieval) |
| `precheck_unknown` | counter | `PrecheckUnknown` | hashes not classified, admitted fail-open; includes every hash of a failed request |
| `precheck_errors` | counter | `PrecheckErrors` | requests that failed (transport, non-200, decode) |
| `precheck_dropped` | counter | `PrecheckDropped` | DHT results dropped because the precheck buffer was full |
| `precheck_buffer` | gauge (1 Hz) | **new** accessor | results waiting in the precheck batcher |

Conservation: `precheck_hashes = existing + missing + unknown` for every completed request. Statistics-v1 has the
same rule for `exists_hashes`.

### 4.3 Metadata retrieval: activity, saturation, outcomes and failure categories

| Key | Kind | Source | Definition |
|---|---|---|---|
| `leech_started` | counter | `LeechStarted` | hashes for which retrieval started |
| `leech_joined` | counter | `LeechJoined` | peers added to a retrieval already running for the hash |
| `leech_busy` | counter | `LeechBusy` | dropped: the active-leech limit was reached (**saturation**) |
| `leech_gate` | counter | `LeechGate` | dropped: the local queue was full (admission gate closed) |
| `retrieval_succeeded` | counter | `RetrievalStats.Succeeded` | metadata retrieved and verified |
| `retrieval_exhausted` | counter | `.Exhausted` | every candidate peer failed |
| `retrieval_cancelled` | counter | `.Cancelled` | abandoned because the sink terminated |
| `retrieval_failed_connection` | counter | `.Connection` | attempt failures, category connection |
| `retrieval_failed_handshake` | counter | `.Handshake` | category handshake |
| `retrieval_failed_timeout` | counter | `.Timeout` | category timeout |
| `retrieval_failed_timeout_connect` | counter | `.TimeoutConnect` | **part of** `retrieval_failed_timeout`, ended before TCP connected |
| `retrieval_failed_protocol` | counter | `.Protocol` | category protocol |
| `leech_active` | gauge (1 Hz) | `Sink.Active()` | active leeches. Saturation is `leech_active ÷ config.leech_max_active` |

The four `retrieval_failed_*` categories, excluding `_timeout_connect`, are disjoint attempt counts. Outcomes count
hashes. The charts never stack attempts and hashes together.

### 4.4 Local delivery queue and quarantine

| Key | Kind | Source | Definition |
|---|---|---|---|
| `enqueue_appended` | counter | `EnqueueAppended` | records committed to the local queue |
| `enqueue_duplicate` | counter | `EnqueueDuplicate` | records already queued locally |
| `enqueue_invalid` | counter | `EnqueueInvalid` | records dropped as invalid metadata |
| `enqueue_too_large` | counter | `EnqueueTooLarge` | records quarantined locally at enqueue (`record_too_large`) |
| `enqueue_errors` | counter | `EnqueueErrors` | enqueue failures |
| `dropped_queue_full` | counter | `DroppedQueueFull` | `crawl_dropped_queue_full` |
| `dropped_shutdown` | counter | `DroppedShutdown` | `crawl_dropped_shutdown` |
| `queue_full_rejections` | counter | `crawlqueue.Stats.FullRejections` | appends refused with `ErrQueueFull` |
| `queue_checkpoint_runs` | counter | `.CheckpointRuns` | WAL checkpoints attempted |
| `queue_checkpoint_incomplete` | counter | `.CheckpointIncomplete` | PASSIVE checkpoints that could not finish |
| `queue_checkpoint_failures` | counter | `.CheckpointFailures` | failed checkpoints |
| `queue_append_commits` | counter | `.AppendCommits` | group-commit transactions |
| `queue_append_commit_ms` | counter | `.AppendCommitNanos` ÷ 10^6 | wall time in those commits (mean commit time = ms ÷ commits) |
| `queue_records` | gauge | `.QueueRecords` | records waiting for delivery |
| `queue_bytes` | gauge | `.QueueBytes` | their payload bytes |
| `quarantine_records` | gauge | `.QuarantineRecords` | records in local quarantine |
| `quarantine_bytes` | gauge | `.QuarantineBytes` | their payload bytes |
| `queue_wal_bytes` | gauge | `.WALBytes` | size of the `-wal` file |

The fill ratio is `(queue_bytes + quarantine_bytes) ÷ config.queue_max_bytes`, computed from the same report.

### 4.5 Delivery activity and failures

| Key | Kind | Source | Definition |
|---|---|---|---|
| `send_batches` | counter | `SendBatches` | submit requests sent |
| `send_acked` | counter | `SendAcked` | records acknowledged by `202` |
| `send_quarantined` | counter | `SendQuarantined` | records quarantined on a recognised record-specific error |
| `send_retryable` | counter | `SendRetryable` | retryable failures (5xx, 429, timeout, reset) |
| `send_ambiguous` | counter | `SendAmbiguous` | not-acknowledged responses |
| `send_unauthorized` | counter | `SendUnauthorized` | `401`/`403` |
| `send_unrecognised` | counter | `SendUnrecognised` | `crawl_send_unrecognised_rejections` |
| `send_guard_trips` | counter | `SendGuardTrips` | systemic-failure guard activations |
| `send_bisections` | counter | `SendBisections` | bisection splits |
| `delivery_oldest_age_s` | gauge, *optional* | **new**: the head row's `EnqueuedAt` remembered by the sender's last `Peek` | age of the oldest queued record; `null` when the queue is empty or nothing was peeked yet. No extra SQLite read |
| `delivery_failing` | gauge (1 Hz) | **new** accessor on the delivery `health` tracker | 1 while a delivery outage is in progress, else 0. `sum ÷ n` is the share of the interval spent failing |

### 4.6 Egress filtering

| Key | Kind | Source | Definition |
|---|---|---|---|
| `egress_refused_learned` | counter | `Policy.Counts` | learned addresses refused |
| `egress_refused_udp` | counter | `Policy.Counts` | UDP sends refused |
| `egress_refused_tcp` | counter | `Policy.Counts` | TCP dials refused |

Only counts. A refused address is never reported (A12).

### 4.7 Runtime resource usage and uptime

| Key | Kind | Source | Definition |
|---|---|---|---|
| `cpu_ms` | counter | `syscall.Getrusage(RUSAGE_SELF)`, user + system | process CPU time. Cores used = Δ`cpu_ms` ÷ Δcovered ms |
| `gc_cycles` | counter | `runtime/metrics` `/gc/cycles/total:gc-cycles` | completed GC cycles |
| `go_memory_bytes` | gauge | `/memory/classes/total:bytes` | memory mapped by the Go runtime |
| `heap_live_bytes` | gauge | `/gc/heap/live:bytes` | live heap after the last GC |
| `goroutines` | gauge | `/sched/goroutines:goroutines` | goroutines |
| `rss_bytes` | gauge, *optional* | Linux `/proc/self/statm` | resident set size; `null` elsewhere or on read failure |
| `open_fds` | gauge, *optional* | Linux, count of `/proc/self/fd` entries | open file descriptors; `null` elsewhere or on failure |

`uptime_ms` is a top-level field. It is shown as "up for …", and sessions started per bucket are drawn as restart
markers (§6.3). The collector uses `runtime/metrics`, not `runtime.ReadMemStats`, so a report never stops the world.

### 4.8 Telemetry self-observation

| Key | Kind | Source | Definition |
|---|---|---|---|
| `telemetry_failed` | counter | **new** | reports that were not acknowledged (any non-`202`) |
| `telemetry_skipped` | counter | **new** | ticks skipped because the previous report was still in flight, or during a pause |

Ingest counts what it received in the latest row (§6.4): stored, duplicate, stale, rebaselined, missing by sequence
gap, and refused sessions.

### 4.9 Version and effective non-secret configuration (A10)

`build`, all required. The grammar is checked by ingest and pinned in SQL `CHECK`s:

| Key | Grammar | Source |
|---|---|---|
| `version` | `^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$` (`dev` allowed) | `buildinfo.Version` |
| `commit` | `^([0-9a-f]{7,40}\|unknown)$` | `buildinfo.Commit` (or VCS info) |
| `go` | `^go[0-9][0-9a-z.+-]{0,31}$` | `runtime.Version()` |
| `os`, `arch` | `^[a-z0-9]{1,16}$` | `runtime.GOOS`, `runtime.GOARCH` |

`config` holds numbers and booleans only. These are the effective values after defaults, environment, file and flags
are applied:

| Key | Type | Option |
|---|---|---|
| `telemetry_interval_s` | int | §7.1 |
| `leech_max_active` | int | `--leech-max-active` |
| `leech_deadline_s` | int | `--leech-deadline` |
| `leech_max_n` | int | `--leech-max-n` |
| `max_rps` | int | `--max-rps` |
| `indexer_max_neighbors` | int | `--indexer-max-neighbors` |
| `indexer_count` | int | number of `--indexer-addr` values (**count only**) |
| `bootstrap_node_count` | int | number of `--bootstrap-node` values (count only) |
| `filter_allowlist` | bool | `--filter-nodes-cidrs` non-empty (allowlist mode) |
| `filter_cidr_count` | int | number of allowlist CIDRs (count only) |
| `deny_cidr_count` | int | number of `--deny-cidrs` (count only) |
| `allow_non_global` | bool | `--allow-non-global-addrs` |
| `queue_max_bytes` | int | `--queue-max-bytes` |
| `log_level` | enum `debug\|info\|warn\|error` | `--log-level` |
| `summary_interval_s` | int | `--summary-interval` |
| `pyroscope_enabled` | bool | `--pyroscope` non-empty (the URL is **not** sent) |

The following are never sent:

- the ingest URL and token;
- the queue directory path;
- the indexer listen addresses, bootstrap host names and CIDR lists themselves;
- the Pyroscope URL;
- anything from the environment that is not in this table.

Counts only is recommendation **U4**.

## 5. Ingest semantics: deduplication, deltas, restarts and missing samples

### 5.1 Buckets and the clock

A report is attributed to the UTC minute in which **ingest received it**, using ingest's clock. The 5-minute and
hourly buckets are derived from that minute. The crawler's `sent_at` is never a bucket key, because crawler clocks are
untrusted. Ingest only records the skew (`sent_at` − receipt time) in the latest row for display. The *length* of
time a report covers comes from the crawler's monotonic clock (`interval_ms`, or the uptime difference, §5.2).
Network delay therefore never distorts rates.

### 5.2 Per-session state and the decision table

Ingest keeps one row per `(crawler_id, session_id)` (`crawler_telemetry_session`). The row holds `last_seq`,
`last_uptime_ms`, `last_received_at`, `ended` and the last cumulative value of every counter. The handler's
transaction locks that row (`SELECT … FOR UPDATE`, or `INSERT … ON CONFLICT DO NOTHING` followed by the lock). The
transaction is therefore serialised per session across concurrent requests and across ingest instances.

| Situation | Result | Effect |
|---|---|---|
| unknown session, `seq = 1` | `stored` | delta = the cumulative counters (the process started from zero); covered = `uptime_ms`; `sessions_started += 1` |
| unknown session, `seq > 1` | `rebaselined` | **no delta is stored.** Only the session row is created. This happens when ingest missed the session's first reports, or after the session row was pruned. Ingest cannot tell which, so it never risks counting a period twice and never attributes an unknown period. Counted in `reports_rebaselined` |
| known session, `seq = last_seq` | `duplicate` | nothing changes (a retried or replayed report) |
| known session, `seq < last_seq` | `stale` | nothing changes. Its counts are already contained in the newer cumulative values |
| known session, `seq > last_seq`, every counter ≥ its last value, `uptime_ms > last_uptime_ms` | `stored` | delta = current − last; covered = `uptime_ms − last_uptime_ms`; `reports_missing += seq − last_seq − 1` |
| known session, `seq > last_seq`, but a counter decreased or uptime did not grow | `rebaselined` | a reset inside one session, which only a defect can cause. Nothing is stored; the state is replaced; `counter_resets += 1` |
| covered time longer than the gap limit (**U3**: max(5 × interval, 15 min)) | `rebaselined` | the delta spans a long gap. It is not stored, so it is not attributed to one bucket; the state advances. The gap stays visible as missing minutes |
| `final = true` | as above | the session row is marked `ended`, and the page shows "stopped" instead of "not reporting" (§8.4) |

**Why this satisfies A5.**

- *Missing samples.* When a report is lost (crawler drop, ingest unavailable), the minutes it would have filled have
  no row: a gap. The next report's delta covers the whole time since the last stored report. It is stored **once**, in
  the receipt minute, with its true `covered_ms`. It is never divided among the missing minutes. Rates are
  Σdelta ÷ Σcovered, so they stay correct over any period. Counts per bucket can show the accumulated amount in the
  receipt bucket, and the chart marks that bucket as *spans a gap* (§8.3).
- *Fabrication.* No row is ever written for a minute in which no report was received. No row is ever written from
  data that ingest cannot attribute to a known previous report.
- *Restarts.* A crawler restart is a new session that starts from zero. An ingest restart loses nothing, because the
  state is in PostgreSQL. An ingest outage only produces gaps and longer deltas.
- *Repeated reports.* `duplicate` and `stale` are no-ops, decided under the row lock, so a report replayed to two
  ingest instances counts once.

### 5.3 What a stored report writes

One transaction, in a fixed order to avoid deadlocks:

1. Lock the session row.
2. Decide (§5.2).
3. Upsert the minute row of `(crawler_id, minute)`.
4. Upsert the 5-minute row.
5. Upsert the hourly row.
6. Upsert the latest row (`crawler_telemetry_latest`) for configuration, version, gauges' `last` and receipt counters.
7. Update the session row.
8. `COMMIT`, then respond `202`.

The merge rules are the same for all three resolutions (A8):

- counters add;
- `covered_ms` and `reports` add;
- for each gauge: `min` = `LEAST`, `max` = `GREATEST`, `sum` and `n` add;
- `sessions_started`, `gap_reports` (stored reports whose covered time is more than 1.5 × `interval_ms`) and
  `concurrent` (more than one live session reported into the bucket) add.

The 5-minute and hourly rows are written in the same transaction instead of by a later roll-up job. Every
resolution is therefore consistent at every commit and needs no catch-up after restarts or outages. The cost is
three small upserts per report, against one per report plus a periodic job. This follows the hour/day/month
precedent of statistics-v1 §7.

A `duplicate`, `stale` or `rebaselined` report updates only the latest row's receipt counters, `last_report_at` and
the configuration snapshot, plus the session row for `rebaselined`. A refused report (§3.1) writes nothing.

### 5.4 Several sessions under one credential

One credential is meant to run one crawler process. If an operator runs two processes with the same token (a
misconfiguration), each process has its own session, and §5.2 applies to each separately:

- counters of both are added into the same buckets, which is correct for "this credential";
- gauges merge by min/avg/max, which mixes the two processes;
- every bucket where two live sessions reported carries `concurrent > 0`, and the page warns: "more than one process
  is reporting with this crawler's credential".

At most 4 sessions per crawler may be live, meaning they reported within the gap limit. A report from a fifth is
refused (§3.3). Recommendation **U9**.

### 5.5 Counter limits and arithmetic

Deltas and sums saturate at 2^62 in SQL (`LEAST(a + b, 4611686018427387904)`), as in statistics-v1. Gauge `sum`
values use `bigint`. A 15 min report of a 2^40-byte gauge sampled at 1 Hz is far below the limit.

## 6. Database schema (`magnetico_stats`, one #73 migration)

### 6.1 The migration

- File: `internal/opstats/migrations/<UTC timestamp at implementation>__add_crawler_telemetry.go`. Its identifier
  sorts after the baseline `2026_11_28_161112__rc2_baseline_magnetico_stats` and is globally unique (D14). Its
  SHA-256 is added to `checksums.txt`.
- `Up`: `schemamig.SQL(...)` with the literal `CREATE TABLE` and `CREATE INDEX` statements of §6.2. There is no
  procedural code and no data backfill, because there is nothing to backfill.
- `Down`: `schemamig.SQL` with `DROP TABLE` for the five tables. `DataLoss: "drops every crawler telemetry sample,
  aggregate, session and latest snapshot"`. It is reversible with `migrate schema down <id>`, after which an older
  ingest runs again.
- The file refers only to itself and to the allowed helpers (`internal/repocheck`). The generation marker
  `stats_version` stays 1.
- The authoring rule (§11 of the #73 plan) is satisfied: the migration is additive and touches no existing table, so
  an RC2-era writer of `agg_*` is unaffected.
- Applied by ingest at startup (statistics-v1 §6 amendment). A failure disables statistics and telemetry, and
  ingestion continues. It can also be applied with `migrate schema up --schema magnetico_stats`.

### 6.2 Tables

All tables obey statistics-v1 §6:

- fixed-width numerics and timestamps;
- no `bytea`, no JSON, no label, no foreign key;
- `CHECK` constraints for alignment, non-negativity and `min ≤ max`.

The single exception is the five short version strings of `crawler_telemetry_latest`, which need owner approval
(**U1**). Columns are listed by group; the exact DDL is generated by the plan from the inventory of §4. One Go table
holds the inventory, and both the migration test and the documentation test compare against it.

```sql
-- Samples and aggregates: three tables with identical columns.
CREATE TABLE magnetico_stats.crawler_telemetry_minute (
  crawler_id     uuid        NOT NULL,
  bucket_start   timestamptz NOT NULL,      -- UTC minute (5-minute / hour in the other two tables)
  covered_ms     bigint      NOT NULL,      -- Σ covered time of the stored reports
  reports        integer     NOT NULL,      -- stored reports merged into the bucket
  sessions_started integer   NOT NULL,      -- restarts beginning in the bucket
  gap_reports    integer     NOT NULL,      -- stored reports whose covered time > 1.5 × interval
  concurrent     integer     NOT NULL,      -- merges while another live session existed
  -- one bigint per counter of §4 (delta), named as the report key: dht_results, …, telemetry_skipped
  -- four columns per gauge of §4: <g>_min, <g>_max, <g>_sum bigint NULL, <g>_n integer NOT NULL DEFAULT 0
  --   (an optional gauge reported as null contributes nothing; <g>_n = 0 means "not measured in the bucket")
  PRIMARY KEY (crawler_id, bucket_start),
  CHECK (bucket_start = date_trunc('minute', bucket_start AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),
  CHECK (covered_ms >= 0 AND reports >= 1 AND …all counters >= 0…),
  CHECK (…for each gauge: <g>_n = 0 OR <g>_min <= <g>_max…)
);
CREATE TABLE magnetico_stats.crawler_telemetry_5min (… same, CHECK alignment on 5 minutes …);
CREATE TABLE magnetico_stats.crawler_telemetry_hour (… same, CHECK alignment on the hour …);

-- Deduplication state: one row per live or recently seen process session.
CREATE TABLE magnetico_stats.crawler_telemetry_session (
  crawler_id       uuid        NOT NULL,
  session_id       uuid        NOT NULL,
  first_received_at timestamptz NOT NULL,
  last_received_at timestamptz NOT NULL,
  last_seq         bigint      NOT NULL CHECK (last_seq >= 1),
  last_uptime_ms   bigint      NOT NULL CHECK (last_uptime_ms >= 0),
  ended            boolean     NOT NULL DEFAULT false,
  -- one bigint per counter of §4: the last cumulative value (c_<key>)
  PRIMARY KEY (crawler_id, session_id)
);

-- Latest snapshot per crawler (A10): configuration, version, current gauges, receipt counters.
CREATE TABLE magnetico_stats.crawler_telemetry_latest (
  crawler_id        uuid        PRIMARY KEY,
  last_report_at    timestamptz NOT NULL,   -- ingest clock
  last_session_id   uuid        NOT NULL,
  session_started_at timestamptz NOT NULL,  -- receipt time minus uptime, derived
  uptime_ms         bigint      NOT NULL,
  clock_skew_ms     bigint      NOT NULL,   -- sent_at − receipt time, display only
  ended             boolean     NOT NULL,
  build_version     text        NOT NULL CHECK (build_version ~ '^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$'),
  build_commit      text        NOT NULL CHECK (build_commit ~ '^([0-9a-f]{7,40}|unknown)$'),
  build_go          text        NOT NULL CHECK (build_go ~ '^go[0-9][0-9a-z.+-]{0,31}$'),
  build_os          text        NOT NULL CHECK (build_os ~ '^[a-z0-9]{1,16}$'),
  build_arch        text        NOT NULL CHECK (build_arch ~ '^[a-z0-9]{1,16}$'),
  -- one column per config key of §4.9 (integer / bigint / boolean; log_level smallint 0..3)
  -- one column per gauge of §4: <g>_last (NULL when not measured)
  reports_stored, reports_duplicate, reports_stale, reports_rebaselined, reports_missing,
  reports_refused_sessions, counter_resets  bigint NOT NULL DEFAULT 0
);
```

Indexes: the primary keys serve every read (one crawler, one time range) and the per-crawler retention scan. No
secondary index is planned. The retention `DELETE` by `bucket_start` alone (§6.5) scans the table, and that scan is
measured (plan step 9). If it is too slow, a `bucket_start` index is added in the same migration before it is
published.

### 6.3 Derived values (never stored)

- **Rate** of a counter over a bucket or period: Σdelta ÷ (Σ`covered_ms` ÷ 1000) per second. It is unavailable
  when `covered_ms = 0`.
- **Coverage** of a bucket: `min(covered_ms, bucket length) ÷ bucket length`. Below 1 the bucket is drawn as
  partial.
- **Gauge mean**: Σsum ÷ Σn.
- **Saturation**: `leech_active` mean and max ÷ `leech_max_active`.
- **Queue fill**: `(queue_bytes + quarantine_bytes) ÷ queue_max_bytes`.
- **CPU cores**: Δ`cpu_ms` ÷ `covered_ms`.

These use the configuration from the latest row. That row may be newer than the bucket (A10 keeps no history). The
page says so where it matters: saturation and fill are labelled "against the current limit".

### 6.4 Privacy

No column holds a payload, info hash, name, path, address, credential or digest. The crawler is identified by its
UUID only. The latest row never stores the client address: `crawler_activity.last_ip` stays the only address and is
updated by delivery only (**U10**). A schema test pins the column types:

- only `uuid`, `timestamptz`, `bigint`, `integer`, `smallint` and `boolean`;
- plus exactly the five `build_*` `text` columns, each with its `CHECK`.

### 6.5 Retention (A7)

Ingest housekeeping prunes at most every 10 minutes, after a successful statistics flush, on any instance (the
statement is idempotent):

```sql
DELETE FROM magnetico_stats.crawler_telemetry_minute
 WHERE ctid = ANY (ARRAY(SELECT ctid FROM magnetico_stats.crawler_telemetry_minute
                          WHERE bucket_start < now() - interval '30 days' LIMIT 5000));
-- the same for crawler_telemetry_5min with interval '365 days'
-- crawler_telemetry_session: rows with last_received_at < now() - interval '48 hours'
```

- Each pass runs at most 20 batches per table, under a 10 s deadline.
- An unfinished backlog continues at the next pass.
- Hourly rows and latest rows are never pruned.
- A crawler that is disabled in the registry keeps its history, and so does a crawler whose registry row is gone
  (there is no removal command; **U5**).

Pruning a session row after 48 h of silence is safe: a later report of that session is `rebaselined` (§5.2), never
double-counted.

### 6.6 Growth estimate (to be measured, plan step 9)

§4 defines 55 counters and 15 gauges. With 4 columns per gauge and 5 bookkeeping columns, a row has about 122
columns × 8 B ≈ 1.0 KiB including the header.

| Table | Rows per crawler | Size per crawler |
|---|---|---|
| minute | 43,200 (30 d) | ~44 MiB |
| 5 min | 105,120 (365 d) | ~105 MiB |
| hour | 8,760 per year | ~9 MiB per year, unbounded (A7) |

That is about **150 MiB steady state per crawler**, plus about 9 MiB per year. Indexes add about 10 %. TOAST is not
involved. The estimate is not a promise; the plan measures it (U13).

## 7. Crawler behaviour

### 7.1 Configuration

| Option | Env / YAML / flag | Default | Validation |
|---|---|---|---|
| reporting interval | `MAGNETICO_CRAWL_TELEMETRY_INTERVAL`, `telemetryInterval`, `--telemetry-interval` | `60s` (A2) | `15s` ≤ value ≤ `15m` |
| disable telemetry | `MAGNETICO_CRAWL_TELEMETRY_DISABLED`, `telemetryDisabled`, `--telemetry-disabled` | `false` | boolean |

Telemetry uses the existing ingest URL and token, so it has no second credential and no second URL. **U11**
covers the bounds and the separate switch.

### 7.2 Collection

- Every metric source is an atomic counter or an existing accessor. No lock is added to a hot path (DHT loop, leech,
  enqueue, sender).
- The 1 Hz sampler reads three cheap values (`Sink.Active()`, the precheck buffer length and the delivery health
  flag) into a fixed array of accumulators.
- `crawlqueue.Stats()` (which `stat`s the WAL file), `runtime/metrics`, `getrusage` and `/proc` are read **once per
  report**.
- Memory is fixed: one report struct, about 4 KiB encoded. Nothing grows with traffic, and no per-hash or per-peer
  state exists.

### 7.3 Reporting

- One goroutine owns the reporter. It uses a ticker on the monotonic clock, with a first report one interval after
  start.
- **At most one request is in flight.** A tick that finds the previous request still running is skipped
  (`telemetry_skipped`); the next report's delta covers it.
- **There is no retry and no queue (A3).** A failed report is dropped. Because counters are cumulative, the next
  stored report carries the totals, so a dropped report costs resolution, not totals.
- The request timeout is 10 s. It uses the delivery client's transport for connection reuse and HTTP/2 multiplexing
  over TLS. On plain loopback HTTP/1.1 it may open its own connection. It uses separate request contexts, and it
  never takes a delivery slot or waits for the delivery goroutine.
- `seq` increases for every report built and sent. A sequence gap seen by ingest equals the number of reports lost
  or skipped.
- **Pauses:** after `404`, `405`, `400`, `413` or `415` the reporter pauses for 1 h; after `503` it pauses for
  `Retry-After`, bounded to [interval, 15 min]. One warning is logged per pause cause and hour.
- **Graceful shutdown:** after `Pipeline.Stop` returns, one last report with `final: true` is sent within a 2 s
  deadline, unless telemetry is disabled or paused. The crawler's worst-case shutdown grows by 2 s
  (crawler-ingest-delivery-v1 §8 is amended).
- Log lines carry status, code and counts only. They never include the body, token or URL path parameters.

### 7.4 Interference guarantees (A11)

Telemetry can delay crawling or delivery only through CPU and one request per interval on the shared transport. The
following tests pin this (plan step 9):

- ingest answering `503`, hanging until the timeout, or the telemetry endpoint missing: the DHT result rate and
  delivery throughput stay within noise of telemetry disabled;
- the telemetry goroutine blocked indefinitely: the pipeline still shuts down within its documented bound plus 2 s.

## 8. Administrative UI

### 8.1 Routes (read-only, `Admin` / `AdminJSON` access classes, `GET` only)

| Route | Content |
|---|---|
| `GET /admin/crawlers` | the existing list, plus the columns **Telemetry** (reporting / stale / stopped / not reporting / unavailable, with age) and **Version** |
| `GET /admin/crawlers/{id}` | the new crawler page (§8.2). `{id}` is a canonical UUID; anything else is `400`, and an unknown id is `404` |
| `GET /admin/api/crawlers/{id}/series?group=&range=&end=` | JSON for one chart group (§8.3). Parameters are parsed strictly, as in web-v1 §6.1.2 |

### 8.2 Crawler page

1. **Header.** Name, short UUID, enabled or disabled, registry dates, and the existing delivery activity
   (`crawler_activity`: last seen, last submission, last address).
2. **Telemetry state.**
   - The freshness state, with the age of the last report.
   - Uptime, the session start (derived), and the clock skew when it exceeds 5 s.
   - Receipt counters: stored, duplicate, stale, rebaselined, missing and refused sessions.
   - A warning when `concurrent > 0` in the last 24 h.
3. **Version and configuration.** The latest snapshot, as a two-column table, labelled "as reported at …". It shows
   no history (A10).
4. **Current values.** Rates over the newest minute sample, and the gauges' `last` values. These are labelled with
   their sample time and are never shown as live.
5. **Charts.** One uPlot chart per group, with a range selector (hour / day / week / month / year) and older/newer
   navigation.

### 8.3 Chart groups, ranges and resolution (A9)

| Range | Source table | Points | Navigation |
|---|---|---|---|
| hour | minute | 60 | `end` moves by one hour, back to 30 days (retention) |
| day | minute | 1,440 | by one day, back to 30 days |
| week | 5 min | 2,016 | by one week, back to 365 days |
| month | hour | ~720 | by one month, unbounded |
| year | hour | ~8,760 | by one year, unbounded |

Ranges are **rolling windows ending at `end`**, which defaults to now. `end` is aligned to the source resolution.
**U8** discusses calendar periods instead.

| Group | Lines |
|---|---|
| DHT | results/s; messages received/sent per s; routing-table nodes (mean, min–max band); UDP errors, bootstraps and clearings as per-bucket counts |
| Prechecks | hashes/s stacked existing / missing / unknown; requests/s; errors and dropped per bucket; precheck buffer (mean, max) |
| Retrieval | started / joined / busy / gate per s; outcomes succeeded / exhausted / cancelled per s; attempt failures per s stacked by category (connection, handshake, timeout, protocol; timeout-before-connect as an overlay line); saturation (mean and max active ÷ current limit) |
| Local queue | queue bytes and quarantine bytes (mean, max); records; WAL bytes; fill against the current limit; enqueue outcomes per s; drops per bucket |
| Delivery | acknowledged records/s; batches/s; failures per bucket by class; oldest queued age (mean, max); share of time failing |
| Egress | refused learned / UDP / TCP per s |
| Runtime | CPU cores; Go memory, live heap, RSS (mean, max); goroutines; open FDs; GC cycles per minute; restart markers from `sessions_started` |
| Telemetry | reports per bucket; gap reports; concurrent-session warnings |

**Display rules.** These follow statistics-v1 §5 and AGENTS.md (09A):

- A bucket without a row is a gap, never zero.
- A gauge with `n = 0` is missing.
- A bucket whose `gap_reports > 0` carries the note `spans_gap` ("includes counts accumulated during a gap of N min").
- A bucket with coverage below 1 carries the note `partial`.
- `concurrent > 0` carries the note `concurrent_sessions`.
- Rates use Σdelta ÷ Σcovered and never average averages.
- Cached or stale data says so with its fetch time on every chart.

### 8.4 Freshness of a crawler's telemetry

The thresholds use `last_report_at` (ingest clock) and the interval from the latest configuration:

| State | Condition |
|---|---|
| reporting | age ≤ 2 × interval + 30 s |
| stale | age ≤ 15 min |
| stopped | the last report had `final = true` |
| not reporting | otherwise, or no row at all ("no telemetry received", for example from a crawler older than this feature) |
| unavailable | the telemetry tables cannot be read (§8.5) |

### 8.5 Read model, cache and degradation

- The read model lives in `internal/web/admin/stats`, next to the existing one.
- Computations are cached for 60 s per `(crawler, group, range, end)` under the existing immutable cache rules
  (bounded distinct loads, last-known-good kept, aged when served).
- Each query selects only the group's columns for one crawler and one range, through the primary key.
- **The telemetry status is separate from the ingest statistics status.** A missing grant on the new tables, or a
  `magnetico_stats` history without the telemetry migration, makes only the telemetry parts say *pending* or
  *unavailable*, with the missing privilege named. The existing dashboard and crawler list keep working. This needs
  `MissingPrivileges` to check the telemetry tables as their own group (plan step 5; **U6**).
- The web role needs `SELECT` on the five new tables. The existing documented `GRANT SELECT ON ALL TABLES IN SCHEMA
  magnetico_stats` covers them only if it is run after the migration.

## 9. Failure handling

| Event | Behaviour |
|---|---|
| ingest unreachable, `5xx`, timeout | the report is dropped and the next tick sends a new one; ingest sees a gap and then one long delta (§5.2) |
| ingest without the endpoint (older release) | `404`; one warning; 1 h pause; delivery is unaffected |
| statistics disabled, schema absent or pending, tables without privilege | `503 telemetry_unavailable` with `Retry-After`; nothing stored; delivery and the ingest statistics are unaffected |
| telemetry transaction fails or times out (5 s) | `503 storage_unavailable`; the transaction is rolled back, and the state is unchanged, so the next report covers the period |
| commit outcome ambiguous (connection lost around `COMMIT`) | the crawler sees a failure and has already moved on. Its next report has a higher `seq`: if the lost commit applied, the delta is relative to it; if it did not, the delta is relative to the previous state. Neither case double-counts or loses totals |
| PostgreSQL unavailable | as above. Telemetry holds no connection from the submit or existence pools, and its 2-connection pool fails fast. Authentication of cached credentials keeps working, as for delivery |
| crawler restart | a new session (§5.2); `sessions_started` marks it |
| ingest restart, several ingest instances | state in PostgreSQL; row locks serialise a session; any instance may receive any report |
| crawler clock wrong | does not affect buckets (§5.1); shown as clock skew |
| ingest clock step | a backward step puts reports into an already existing minute (merged, never double-counted); a forward step leaves a gap. Telemetry does not reuse the statistics recorder's hour clamp, because each report is independent |
| two processes with one credential | counted per session; flagged (§5.4) |
| report of a fifth concurrent session | refused and counted |
| invalid report | `400`; nothing stored; 1 h pause on the crawler |

Every repeated failure is logged once per state, keyed by SQLSTATE class, without driver text (statistics-v1 §8).

## 10. Bounded resource usage (summary)

| Resource | Bound |
|---|---|
| crawler memory | one report and 3 × 1 Hz accumulators, constant |
| crawler CPU | one `runtime/metrics` read, one `getrusage`, two small `/proc` reads and one JSON encode per interval; three atomic loads per second |
| crawler network | one request of about 4 KiB per interval (minimum interval 15 s); at most one in flight |
| ingest concurrency | 4 handler slots; excess gets `503 busy` |
| ingest connections | dedicated pool of 2; 5 s transaction deadline |
| ingest memory per request | ≤ 16 KiB body plus a fixed struct |
| database rows | per crawler: 43,200 minute, 105,120 5-minute, 8,760 hourly rows per year, ≤ 4 live and recently seen session rows, 1 latest row; bounded by the registry, never by traffic |
| housekeeping | ≤ 20 × 5,000-row batches per table per pass, 10 s deadline, at most every 10 min |

## 11. Compatibility and upgrade

| Combination | Behaviour |
|---|---|
| new crawler → old ingest | `404`, one warning per hour, delivery unchanged |
| old crawler → new ingest | no telemetry; the page says "no telemetry received" |
| new ingest, `magnetico_stats` absent | `503 telemetry_unavailable`; the page says statistics are not initialised (as today) |
| new ingest, migration pending (`…_SCHEMA_AUTO_MIGRATE=false`) | `503 telemetry_unavailable` until `migrate schema up` |
| old web, new `magnetico_stats` history | the existing #73 behaviour: statistics *unavailable* until web is updated |
| new web, old `magnetico_stats` history | telemetry *pending*; everything else unchanged |
| rollback | `migrate schema down <id>` drops the telemetry tables (data loss stated); an older ingest then runs |
| report format v2 later | ingest accepts every version it knows; a newer crawler against an older ingest gets `400 unsupported_version` and pauses for 1 h. Documented order: **ingest first, then web and crawlers** (U7) |

The crawler's delivery protocol, the record format, the ingest queue, `magneticod` and `magnetico_ingest` are
unchanged.

## 12. Tests (acceptance)

These are listed per plan step in the implementation plan. They must cover:

- **Protocol:**
  - strict decoding: unknown field, duplicate key, trailing data, wrong types;
  - every validation bound and the grammars;
  - status codes and error bodies (no reflection of values);
  - method → auth → content-type order, with the body unread before auth;
  - the body limit, the 4-slot limit (`503 busy`) and `telemetry_unavailable` for each cause.
- **Semantics:** every row of the §5.2 decision table, including:
  - a duplicate and a stale report after an ambiguous commit;
  - a sequence gap;
  - an unknown session with `seq > 1`;
  - a counter decrease;
  - a long gap;
  - `final`;
  - five concurrent sessions;
  - the same report sent to two ingest instances concurrently, counted once.
- **Aggregation:**
  - minute, 5-minute and hourly rows are equal to an oracle that merges the stored reports;
  - gauge merge (min/avg/max with `sum`/`n`);
  - saturation at 2^62;
  - bucket alignment `CHECK`s refuse misaligned rows.
- **No fabrication:** a property test with random loss and duplication shows that Σ stored deltas plus rebaselined
  amounts equal the final cumulative values, and that no minute without a received report has a row.
- **Retention:**
  - expired rows are pruned in bounded batches;
  - hourly and latest rows are kept;
  - session prune followed by a late report gives `rebaselined`.
- **Migration:**
  - up, down, up on PostgreSQL 17 (CI) and 16 (local);
  - checksum pinned;
  - repocheck rules;
  - status `pending` → `up` seen by web without a restart.
- **Privacy:**
  - column-type pin (§6.4);
  - the report struct has no string field other than `build`;
  - no address, URL or path in any report;
  - log lines carry no body or token.
- **Crawler:**
  - the collector reads every counter of §4, checked against the inventory table;
  - 1 Hz accumulators;
  - one request in flight and skip counting;
  - pauses per status, `Retry-After` bounds;
  - final report within 2 s;
  - telemetry disabled sends nothing.
- **Interference (A11):**
  - ingest telemetry hanging, failing or missing does not change delivery or crawling;
  - the telemetry tables locked does not change admission (as the Task 09A sabotage);
  - statistics disabled leaves crawler and ingest functional.
- **Web:**
  - the routes are admin-only and `GET`-only;
  - strict parameter parsing, `400`, `404`;
  - gaps are not zero;
  - notes;
  - telemetry degradation separate from the dashboard;
  - real-browser render of the charts (headless Chrome, as in Task 09B).
- **Documentation tests:** the metric names in the normative spec, the inventory table, the DDL and the report
  struct agree. This extends the statistics-v1 name test.

## 13. Amendments to existing documents (applied with the implementation, after approval)

| Document | Change |
|---|---|
| `docs/specs/crawler-telemetry-v1.md` | new: this specification, normative |
| `docs/specs/statistics-v1.md` | §1: crawler-side statistics and per-crawler time series move from non-goals to the telemetry contract. §6: the five new tables. §10.1: the `build_*` exception (U1). §8: telemetry rows in the failure table |
| `docs/specs/crawler-ingest-delivery-v1.md` | §5: the third endpoint and its codes. §8: crawler shutdown + 2 s. §10: the two crawl options. §14: telemetry is no longer post-release; `/metrics` stays post-release |
| `docs/specs/web-v1.md` | §6.1 route table: the crawler page and its JSON route. §2.7: `SELECT` on the telemetry tables |
| `AGENTS.md` | the statistics privacy rule names the `build_*` exception, and telemetry is listed as a statistics source that must never affect crawling or ingestion |
| `docs/operator-statistics.md`, `docs/crawler.md`, `docs/web-deployment.md` | reading the crawler page; the crawl options; re-running the grant after the migration |
| `docs/projects_differences.md` | centralised authenticated crawler telemetry, compared with the upstream Prometheus endpoint (diagram and table) |
| `docs/wip/README.md` | index row for task 11 |

## 14. Unresolved decisions (owner)

Each item names the recommendation, the alternatives and what each costs.

| # | Question | Recommendation | Alternatives and trade-offs |
|---|---|---|---|
| **U1** | Version strings in `magnetico_stats`, which forbids `text` (statistics-v1 §10.1, AGENTS.md) | Five `text` columns in `crawler_telemetry_latest` only, each with a strict grammar `CHECK` and a schema test, as a second pinned exception next to `schema_migrations` | (a) Encode the version numerically (major, minor, patch, pre-release kind and number) and the commit as two `bigint`s: no exception, but `dev` and non-SemVer builds cannot be shown faithfully, and the code is clumsy. (b) Do not store the version: violates the issue's goal |
| **U2** | Ingest write path | Synchronous: one transaction per report in the handler, on a dedicated 2-connection pool. The `202` then means "stored", deduplication is exact, and nothing is lost on an ingest crash | Buffer in memory and write with the statistics flush (60 s): fewer transactions, but reports are lost on an ingest crash, and dedupe across instances needs the same session-row logic anyway. Both stay outside the admission path. The synchronous path is a write per telemetry request, bounded by the registry, which the statistics rule "no write per request" does not cover (that rule concerns ingestion requests) |
| **U3** | Gap limit for attributing a delta | Rebaseline (do not store) a delta whose covered time exceeds max(5 × interval, 15 min). Short losses keep exact totals; long outages leave honest gaps and no misleading spike | (a) Always store, flagged `spans_gap`: exact totals over long ranges, but one bucket can hold hours of counts, and its `covered_ms` exceeds the bucket length. (b) Smaller limit (2 × interval): loses totals more often |
| **U4** | Configuration detail | Numbers, booleans and *counts* of lists. No addresses, host names or CIDRs | Send the CIDR lists and bootstrap host names: more useful for diagnosis, but they are network topology the owner may not want centralised, and they need `text` or arrays (U1 again) |
| **U5** | Telemetry of a crawler disabled or absent from the registry | Keep it (hourly rows forever, as A7 says), show it on the crawler page while the registry row exists, and never show orphans | Delete a crawler's telemetry when it is disabled: loses history and needs a write path from the CLI into `magnetico_stats` |
| **U6** | Web grants for tables added by a later migration | Separate telemetry status in the reader, so a missing grant degrades only telemetry. Document re-running the grant after upgrades, and optionally `ALTER DEFAULT PRIVILEGES FOR ROLE <owner> IN SCHEMA magnetico_stats GRANT SELECT ON TABLES TO magnetico_web_rt` | Have the migration grant to a fixed role name: the migration cannot know the role, and #73 migrations are role-agnostic |
| **U7** | Version negotiation | Strict decoding with `v`; ingest supports every version it knows; documented order ingest first; the crawler pauses for 1 h on `unsupported_version` | Lenient decoding that ignores unknown fields: easier mixed versions, but silently drops data and contradicts the strict style of the ingest protocol |
| **U8** | Range navigation | Rolling windows ending at `end` (default now) | Calendar periods (day = UTC day …) as on the existing dashboard: consistent with `/admin`, but "the last hour" is the most common question for a crawler, and a calendar hour starting now is mostly empty |
| **U9** | Several processes under one credential | Count per session, sum counters, flag `concurrent`, at most 4 live sessions | Refuse every session but the newest: hides a misconfiguration's traffic and loses counts. Last writer wins: double-counts |
| **U10** | Does telemetry update `crawler_activity.last_seen_at` / `last_ip`? | No: activity stays a delivery fact; telemetry has its own `last_report_at` | Yes: one "last seen" for both, but the address would then also come from telemetry, and the activity semantics of statistics-v1 change |
| **U11** | Interval bounds and switch | `15s`–`15m`, plus a separate `telemetryDisabled` | `0` meaning disabled (one option fewer, but a magic value); a smaller minimum (more rows than A7's minute resolution can use); a server-side kill switch only (the crawler would still send) |
| **U12** | Accounting of telemetry requests in the ingest statistics | Authentication counters (`auth_cache_*`, `auth_db_lookups`, `rejected_auth`, `rejected_unavailable_auth`) include telemetry requests, because they share the authenticator. Submit, exists and the `rejected_*` request classes do not. Documented in statistics-v1 §3 | Add telemetry request counters to `agg_*`: a change to the existing statistics tables and their ingest writer, for little value, since the per-crawler receipt counters already exist |
| **U13** | Storage (~150 MiB per crawler, about 70 % of it in 5-minute rows) | Accept A7 and measure in plan step 9 | Fewer columns at 5-minute resolution (only the charted ones), or a shorter 5-minute retention: smaller, but a change to A7/A9 |
| **U14** | Statistics kill switch | The existing `MAGNETICO_INGEST_STATS_DISABLED` also disables telemetry (`503 telemetry_unavailable`) | A separate `MAGNETICO_INGEST_TELEMETRY_DISABLED`: finer control, one more option |
