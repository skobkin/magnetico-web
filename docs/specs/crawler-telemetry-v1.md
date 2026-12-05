# Crawler telemetry v1 — normative contract

Status: implemented for 0.8.0 (#72). This document is the contract between the crawler's telemetry reporter
(`internal/crawler/telemetry`), the report format (`internal/telemetry`), the ingest endpoint and store
(`internal/ingest/server`, `internal/ingest/telemetry`), the telemetry tables of `magnetico_stats`
(`internal/opstats`, migration `2026_11_29_043454__add_crawler_telemetry`) and the crawler page of the
administrator section (`internal/web/admin`). It was approved as revision 3 of
[`docs/wip/11-crawler-telemetry-spec.md`](../wip/11-crawler-telemetry-spec.md); the implementation plan is
[`docs/wip/11-crawler-telemetry-plan.md`](../wip/11-crawler-telemetry-plan.md) and the implementation report
[`docs/wip/11-crawler-telemetry-report.md`](../wip/11-crawler-telemetry-report.md). §15 records how the
implementation settled the points the approved text left open.

Crawler telemetry describes **operation**, not content: counters, gauges, numeric or boolean configuration and
five grammar-checked build strings. It never carries a payload, an info hash, a peer address, a URL, a path or a
credential, and it never affects crawling, delivery, ingestion or the ingest statistics.

## 0. Decisions

| # | Decision (owner) |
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
| U1–U8, U10–U14 | Approved as recommended in revision 1 (summarised in §14) |
| U9 | Approved with corrections: atomic live-session limit, bounded retained state, suppression of ambiguous derived values (§5.5, §8.3) |
| R1–R4, R6, R9, R10 | Accepted (revision 2) |
| R5, R7, R8 | Simplified in revision 3 (§14.2) |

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
crawl process                                                ingest process
 counters (atomics)        ─┐                                 telemetry slot (2, taken BEFORE auth; else 503 busy)
 sampler goroutine, 1 Hz   ─┼─► reporter goroutine ─HTTPS─►    → authenticator (shared; ≤ 2 telemetry requests inside)
 runtime/metrics, /proc    ─┘   (tick, build, send,           → per-crawler in-process rate limit (else 429)
                                 ≤ 10 s, no retry/queue)      → content type, 16 KiB body, strict decode + validate
                                                              → telemetry pool (3 conns), one transaction:
                                                                 crawler row FOR UPDATE (serialises the crawler)
                                                                 → receipt time (DB clock, strictly increasing)
                                                                 → database rate window → session decision
                                                                 → minute / 5 min / hour rows, snapshot
                                                                 → COMMIT → 202
                                                              telemetry housekeeping (own goroutine and connection,
                                                                 per-batch advisory try-lock, SKIP LOCKED)
web ─► /admin/crawlers/{id} ─► cached read model (60 s) ─► SELECT from the telemetry tables
```

The telemetry path shares no goroutine, channel, lock, connection or concurrency slot with:

- the crawler's metadata delivery;
- ingest's admission and existence paths;
- the ingest statistics recorder, writer and flush.

It shares only these, each bounded in §3.3:

- the HTTP listener and the authenticator on the ingest side;
- the HTTP transport (connection reuse) on the crawler side.

## 3. Protocol: `POST /api/ingest/v1/telemetry`

### 3.1 Request

- **Method and path:** `POST /api/ingest/v1/telemetry`. Other methods get `405`.
- **Order of checks:**
  1. method;
  2. telemetry slot (§3.3);
  3. authentication with the same authenticator, cache and lanes as delivery (crawler-ingest-delivery-v1 §5);
  4. per-crawler rate limit (§3.3);
  5. content type `application/json`;
  6. body.

  The body is not read before authentication succeeds. Identity comes only from the credential.
- **Body limit:** 16 KiB (`http.MaxBytesReader`). A v1 report is about 4 KiB.
- **Decoding:** strict. Unknown fields, trailing data, duplicate keys, a missing required field, a wrong JSON type and
  a non-integer number are all errors.

```json
{
  "v": 1,
  "session_id": "4f0c…-…",            // UUIDv4, random per crawler process (A4)
  "seq": 17,                          // 1, 2, 3 … per session, one per transmitted report (§7.3)
  "uptime_ms": 1020345,               // monotonic time since process start
  "interval_ms": 60000,               // monotonic time since the previous transmitted report (since start for seq 1)
  "sent_at": 1764400000123,           // crawler wall clock, Unix ms; clock-skew diagnostics only
  "final": false,                     // true only on the last report of a graceful shutdown
  "build":   { "version": "0.8.0", "commit": "63b2585c…", "go": "go1.27.4", "os": "linux", "arch": "amd64" },
  "config":  { "telemetry_interval_s": 60, "leech_max_active": 32, … },          // §4.9, numbers and booleans only
  "counters":{ "dht_results": 123456, "retrieval_succeeded": 5012, … },          // §4, cumulative since process start
  "gauges":  { "leech_active": {"last": 30, "min": 12, "max": 32, "sum": 1710, "n": 60}, … }   // §4
}
```

The comments are explanatory and are not part of the format.

- Every counter and gauge of §4 is a required key, except the gauges marked *optional*.
- An optional gauge is sent as `null` when it cannot be measured.
- A 1 Hz gauge is sent as `null` when the sampler took no sample during the report's interval (`n = 0`). That is
  normal for a short interval, for example a final report shortly after the previous one, and allowed for any
  interval. A `null` gauge contributes nothing to a bucket. In the latest snapshot its `last` value becomes `NULL`
  ("not measured in the newest report"), and no older value is kept.
- There is no label, map with free keys, free text or array anywhere in the format.

**Validation bounds.** Validation is all-or-nothing: a failure stores nothing. A wrong `v` gets
`400 unsupported_version`; every other failure gets `400 invalid_report`, without saying which field failed.

| Field | Bound |
|---|---|
| `v` | `1` |
| `session_id` | canonical lowercase UUIDv4 |
| `seq` | 1 ≤ `seq` ≤ 2^62 |
| `uptime_ms` | 1 ≤ `uptime_ms` ≤ 315,576,000,000 (10 years) |
| `interval_ms` | 1 ≤ `interval_ms` ≤ `uptime_ms`; for `seq = 1`, `interval_ms = uptime_ms` |
| `sent_at` | 1,577,836,800,000 (2020-01-01) ≤ `sent_at` < 4,102,444,800,000 (2100-01-01) |
| counter | integer, 0 ≤ c ≤ 2^62 |
| gauge `last`, `min`, `max` | integers, 0 ≤ `min` ≤ `last` ≤ `max` ≤ 2^44 (every gauge of §4 is non-negative; 2^44 B = 16 TiB) |
| gauge `n` | 1 Hz gauges: `null` (no sample) or 1 ≤ `n` ≤ min(⌊`interval_ms` ÷ 1000⌋ + 2, 7,200); report-time gauges: `n = 1` |
| gauge `sum` | 1 Hz gauges: `min`·`n` ≤ `sum` ≤ `max`·`n`, checked in 128-bit arithmetic; therefore `sum` ≤ 2^44 · 7,200 < 2^57. Report-time gauges carry one sample: `min` = `max` = `last` = `sum` |
| `config` | within the crawler's own accepted ranges (`opflags`; §15 I2); `queue_max_bytes` ≤ 2^62; `log_level` 0–3 |
| `build` | the grammars of §4.9 |

The crawler guarantees `n ≤ 7,200`: its accumulators stop adding samples at 7,200 per report and keep the min and max
of the samples taken (§7.2).

### 3.2 Responses

| Status | Body / code | Meaning; crawler action |
|---|---|---|
| `202` | `{"result":"stored"\|"duplicate"\|"stale"\|"rebaselined"\|"ended"\|"refused"}`, informational | Processed (§5). The crawler does not need to parse the body; it may log the result at debug level |
| `400` | `invalid_report`, `unsupported_version`, `invalid_request` | Not retried; 1 h pause (§7.3) |
| `401` | `unauthorized`, with `WWW-Authenticate: Bearer` | Logged throttled, like delivery's `401`; the report is dropped |
| `404`, `405` | (an older ingest without the endpoint) | One warning, then a 1 h pause |
| `413`, `415` | | Like `400` |
| `429` | `rate_limited`, with `Retry-After` | Pause for `Retry-After`, bounded to [interval, 15 min] |
| `503` | `busy`, `storage_unavailable`, `telemetry_unavailable`, with `Retry-After` | Pause for `Retry-After`, bounded to [interval, 15 min] |
| `500`, timeout, reset, other | | The report is dropped; the next tick sends a new one |

The error body is the delivery contract's `{"error":{"code":"…","retryable":…}}`. It never contains report values,
tokens or driver text.

`telemetry_unavailable` covers four causes:

- the kill switch `MAGNETICO_INGEST_STATS_DISABLED=true` (U14);
- `magnetico_stats` absent, or not up to date by #73's whole-schema status (§6.8);
- missing telemetry privileges;
- the telemetry store in its failure backoff.

It carries `Retry-After: 600` when the cause is configured and `60` when it is transient.

### 3.3 Server-side bounds

- **Telemetry slots: 2** (`DefaultTelemetrySlots`), separate from the 8 submit and 64 exists slots. A slot is taken,
  without waiting, *before* authentication. A request that finds both slots taken gets `503 busy` without touching
  the authenticator.
- **Shared authenticator.** Because the slot comes first, telemetry holds at most 2 of the authenticator's 8 query
  slots, 2 of its 64 pending digests and 2 of its 1,024 waiting entries. Forged digests stay additionally confined to
  the existing unknown-digest lane. A legitimate crawler's digest is normally already in the 60 s positive cache,
  because its delivery traffic uses the same credential. Its telemetry lookups coalesce with delivery lookups, and
  telemetry adds no cache entries.
- **Per-crawler rate limit, in process.** This check runs after authentication and before the body is read. Each
  ingest instance keeps a token bucket per crawler: burst 8, refill 16 per minute. The buckets live in a map of at
  most 4,096 entries, the bound of the positive authentication cache, with the least recently used entry evicted.
  An eviction can only grant a fresh bucket, so the database limit below still holds. An empty bucket gives
  `429 rate_limited` with `Retry-After` set to the time until the next token (at least 1 s). The database is not
  touched.
- **Per-crawler rate limit, across instances.** This check runs in the database, under the crawler lock (§5.2). At
  most 16 reports per crawler are accepted per minute of the **database clock** (`clock_timestamp()` in the report
  transaction), not of the clamped receipt time of §5.1. A further report gets `429` and changes only
  `reports_rate_limited`. Sixteen per minute is the legitimate worst case: 4 live sessions at the minimum 15 s
  interval. A report in any other minute than the window's opens a new window, including an earlier minute after
  the database clock steps back, so a backward step resets the window instead of refusing the crawler's reports
  until the clock catches up. Around a step the database limit can therefore admit up to two windows' worth in a
  short time; the in-process limiter above still bounds each instance.
- **Transactions.** One transaction per report, with a 5 s deadline and `lock_timeout` 2 s, on the dedicated
  telemetry pool. The pool has at most 3 connections: 2 for handlers and 1 reserved for housekeeping (§6.7).
- **Sessions.** At most **4 live** sessions per crawler, where a session is live if it is not ended and its last
  advancing report is within the gap limit. At most **64 retained** session rows per crawler (§5.3).

## 4. Metric inventory and semantics

**Counters** are monotone `uint64` totals since the start of the crawler process (the session), saturated by the
crawler at 2^62. Ingest stores **deltas** between consecutive reports of a session (§5).

**Gauges** are instantaneous values. For each gauge, a report carries `last`, `min`, `max`, `sum` and `n` over the
samples the crawler took during the report's interval:

- A gauge marked **(1 Hz)** is sampled every second by the sampler goroutine on the monotonic clock.
- Every other gauge is sampled once when the report is built: `n = 1` and `min` = `max` = `last` = `sum` (§3.1).

The mean is `Σsum ÷ Σn`. A gauge is never summed across time.

"New" marks instrumentation that does not exist on `master` and is added by this work. Every other metric already
exists in the code named in the Source column, and telemetry reads it without changing its meaning. The #70 summary
line keeps its format, counters and schedule.

### 4.1 DHT activity

| Key | Kind | Source | Definition |
|---|---|---|---|
| `dht_results` | counter | **new**, `Pipeline.Offer` | info-hash results handed by the DHT event loop to the pipeline (accepted or dropped) |
| `dht_messages_received` | counter | **new**, `mainline.Transport` | KRPC messages decoded from the UDP socket |
| `dht_messages_sent` | counter | **new**, `mainline.Transport` | KRPC messages written to the UDP socket |
| `dht_udp_read_errors` | counter | **new** atomic at `stats.IncUDPError(false)` | socket read errors |
| `dht_udp_write_errors` | counter | **new** atomic at `stats.IncUDPError(true)` | socket write errors |
| `dht_bootstraps` | counter | **new** atomic at `stats.IncBootstrap` | bootstrap rounds |
| `dht_rt_clearings` | counter | **new** atomic at `stats.IncRtClearing` | routing-table clearings |
| `dht_routing_table_nodes` | gauge | **new** accessor (under the table's lock) | nodes in the routing tables of all indexers, summed |

### 4.2 Existence prechecks

On `master`, `PrecheckUnknown` mixes two things: hashes the server returned as unknown, and hashes admitted during
the lookup pause without any request. The hashes of a failed request are counted nowhere. Telemetry therefore uses
**new**, disjoint counters. The existing ones keep their meaning for the summary line.

| Key | Kind | Source | Definition |
|---|---|---|---|
| `precheck_batches` | counter | **new** | batches processed (distinct hashes grouped per batch) |
| `precheck_requests` | counter | `PrecheckRequests` | `/exists` requests started |
| `precheck_hashes_sent` | counter | **new** | distinct hashes in started requests |
| `precheck_existing` | counter | `PrecheckExisting` | sent hashes classified as stored (skipped) |
| `precheck_missing` | counter | **new** | sent hashes classified as missing (admitted) |
| `precheck_unknown_response` | counter | **new** | sent hashes the server returned as unknown (admitted fail-open) |
| `precheck_failed_hashes` | counter | **new** | hashes of a request that failed (admitted fail-open) |
| `precheck_cancelled_hashes` | counter | **new** | hashes of a request cancelled by shutdown (not admitted) |
| `precheck_unsent_hashes` | counter | **new** | hashes of a batch processed during the lookup pause, with no request sent (admitted fail-open) |
| `precheck_errors` | counter | `PrecheckErrors` | requests that failed |
| `precheck_dropped` | counter | `PrecheckDropped` | DHT results dropped because the precheck buffer was full (never reached a batch) |
| `precheck_buffer` | gauge (1 Hz) | **new** accessor | results waiting in the precheck batcher |

The conservation identities hold exactly per batch and are tested:

- `precheck_hashes_sent = existing + missing + unknown_response + failed_hashes + cancelled_hashes`;
- the distinct hashes of all batches equal `precheck_hashes_sent + precheck_unsent_hashes`;
- the hashes admitted fail-open equal `unknown_response + failed_hashes + unsent_hashes`.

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
| `queue_append_commit_ms` | counter | `.AppendCommitNanos` ÷ 10^6 | wall time in those commits |
| `queue_records` | gauge | `.QueueRecords` | records waiting for delivery |
| `queue_bytes` | gauge | `.QueueBytes` | their payload bytes |
| `quarantine_records` | gauge | `.QuarantineRecords` | records in local quarantine |
| `quarantine_bytes` | gauge | `.QuarantineBytes` | their payload bytes |
| `queue_wal_bytes` | gauge | `.WALBytes` | size of the `-wal` file |

### 4.5 Delivery activity and failures

| Key | Kind | Source | Definition |
|---|---|---|---|
| `send_batches` | counter | `SendBatches` | submit requests sent |
| `send_acked` | counter | `SendAcked` | records acknowledged by `202` |
| `send_quarantined` | counter | `SendQuarantined` | records quarantined on a recognised record-specific error |
| `send_retryable` | counter | `SendRetryable` | retryable failures |
| `send_ambiguous` | counter | `SendAmbiguous` | not-acknowledged responses |
| `send_unauthorized` | counter | `SendUnauthorized` | `401`/`403` |
| `send_unrecognised` | counter | `SendUnrecognised` | `crawl_send_unrecognised_rejections` |
| `send_guard_trips` | counter | `SendGuardTrips` | systemic-failure guard activations |
| `send_bisections` | counter | `SendBisections` | bisection splits |
| `delivery_oldest_age_s` | gauge, *optional* | **new** (below) | age of the oldest queued record when the report is built |
| `delivery_failing` | gauge (1 Hz) | **new** accessor on the delivery `health` tracker | 1 while a delivery outage is in progress; `sum ÷ n` is the share of samples taken while failing |

**`delivery_oldest_age_s` is never stale.** The sender remembers the queue id and `EnqueuedAt` of the head row
returned by its last `Peek`. Every `Ack` or `Quarantine` that removes that id clears the memory. The gauge is reported
only while the remembered head is still in the queue, and it is computed at build time as
`max(0, now − EnqueuedAt)`. The queue is FIFO by id, so a remembered head that is still present is still the oldest
row, however long ago it was peeked. When the memory is cleared, or the queue is empty, the gauge is `null`
("unknown"), never an old value. No extra SQLite read is made.

### 4.6 Egress filtering

| Key | Kind | Source | Definition |
|---|---|---|---|
| `egress_refused_learned` | counter | `Policy.Counts` | learned addresses refused |
| `egress_refused_udp` | counter | `Policy.Counts` | UDP sends refused |
| `egress_refused_tcp` | counter | `Policy.Counts` | TCP dials refused |

### 4.7 Runtime resource usage and uptime

| Key | Kind | Source | Definition |
|---|---|---|---|
| `cpu_ms` | counter | `syscall.Getrusage(RUSAGE_SELF)`, user + system | process CPU time |
| `gc_cycles` | counter | `runtime/metrics` `/gc/cycles/total:gc-cycles` | completed GC cycles |
| `go_memory_bytes` | gauge | `/memory/classes/total:bytes` | memory mapped by the Go runtime |
| `heap_live_bytes` | gauge | `/gc/heap/live:bytes` | live heap after the last GC |
| `goroutines` | gauge | `/sched/goroutines:goroutines` | goroutines |
| `rss_bytes` | gauge, *optional* | Linux `/proc/self/statm` | resident set size; `null` elsewhere or on failure |
| `open_fds` | gauge, *optional* | Linux, count of `/proc/self/fd` entries | open file descriptors; `null` elsewhere or on failure |

`uptime_ms` is top-level. Restarts are drawn from `sessions_started` (§6.2). The collector never calls
`runtime.ReadMemStats`.

### 4.8 Telemetry self-observation

| Key | Kind | Source | Definition |
|---|---|---|---|
| `telemetry_failed` | counter | **new** | transmitted reports that were not acknowledged with `202` (failure, timeout or ambiguous) |
| `telemetry_paused_ticks` | counter | **new** | ticks without a report because the reporter was paused (§7.3) |

**`seq` counts transmitted reports only.** A sequence number is assigned when a report is built, and a report is
built only to be transmitted at once. A paused tick builds nothing and consumes no number. A sequence gap seen by
ingest (`reports_missing`) is therefore the number of reports that were transmitted but not stored: lost in transit,
refused by a `5xx`, or timed out. It never counts paused ticks. Ingest's receipt diagnostics are listed in §6.2.

### 4.9 Version and effective non-secret configuration (A10)

`build`, all required. The grammar is checked by ingest and pinned in SQL `CHECK`s (U1):

| Key | Grammar | Source |
|---|---|---|
| `version` | `^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$` (`dev` allowed) | `buildinfo.Version` |
| `commit` | `^([0-9a-f]{7,40}\|unknown)$` | `buildinfo.Commit` (or VCS info) |
| `go` | `^go[0-9][0-9a-z.+-]{0,31}$` | `runtime.Version()` |
| `os`, `arch` | `^[a-z0-9]{1,16}$` | `runtime.GOOS`, `runtime.GOARCH` |

`config` holds numbers and booleans only (U4). These are the effective values after defaults, environment, file and
flags are applied:

| Key | Type | Option |
|---|---|---|
| `telemetry_interval_s` | int | §7.1 |
| `leech_max_active` | int | `--leech-max-active` |
| `leech_deadline_s` | int | `--leech-deadline` |
| `leech_max_n` | int | `--leech-max-n` |
| `max_rps` | int | `--max-rps` |
| `indexer_max_neighbors` | int | `--indexer-max-neighbors` |
| `indexer_count` | int | number of `--indexer-addr` values |
| `bootstrap_node_count` | int | number of `--bootstrap-node` values |
| `filter_allowlist` | bool | `--filter-nodes-cidrs` non-empty |
| `filter_cidr_count` | int | number of allowlist CIDRs |
| `deny_cidr_count` | int | number of `--deny-cidrs` |
| `allow_non_global` | bool | `--allow-non-global-addrs` |
| `queue_max_bytes` | int | `--queue-max-bytes` |
| `log_level` | integer code 0–3: `debug`, `info`, `warn`, `error` (§15 I1) | `--log-level` |
| `summary_interval_s` | int | `--summary-interval` |
| `pyroscope_enabled` | bool | `--pyroscope` non-empty (the URL is not sent) |

The following are never sent:

- the ingest URL and token;
- the queue directory;
- indexer addresses, bootstrap host names and CIDR lists;
- the Pyroscope URL;
- anything not in this table.

**Totals:** 59 counters and 15 gauges.

## 5. Ingest semantics

### 5.1 Clock, buckets and ordering

- **Receipt time.** Each report gets one receipt time, `received_at`, taken from the **PostgreSQL clock** inside its
  transaction, after the per-crawler lock (§5.2) is held:
  `received_at = GREATEST(clock_timestamp(), last_received_at + 1 µs)`, where `last_received_at` is the crawler's
  previous receipt time (any result). There is one clock for every ingest instance. Under the lock, `received_at` is
  strictly increasing per crawler even if the database clock steps back. A backward step merely puts reports into the
  latest minute. The receipt time orders the snapshot and keys the buckets; the database rate window uses the
  database clock itself (§3.3).
- **Buckets.** A report is attributed to the UTC minute of `received_at`. The 5-minute and hourly buckets derive from
  that minute.
- **The crawler clock.** `sent_at` is never a bucket key and plays no part in deduplication. It is used only for the
  clock skew shown on the page.
- **Report intervals.** The *length* of time a report covers comes from the crawler's monotonic clock:
  `covered = uptime_ms − last_uptime_ms` of the session, or `uptime_ms` for an accepted initial report. The interval
  of a stored report is `[received_at − covered, received_at]`.
- **Latest-snapshot ordering.** The latest snapshot (§5.4) is the advancing report with the greatest `received_at`.
  Reports of one crawler commit one after another under the crawler lock, and `received_at` increases strictly, so
  this ordering is total and deterministic. It does not depend on which session or ingest instance a report came
  through.

### 5.2 The per-crawler lock

Every report transaction first runs:

```sql
INSERT INTO magnetico_stats.crawler_telemetry_state (crawler_id) VALUES ($1) ON CONFLICT DO NOTHING;
SELECT … FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1 FOR UPDATE;
```

This serialises all reports of one crawler across sessions and ingest instances, and makes three things atomic per
crawler:

- the live-session limit;
- the retained-session cap;
- the database rate window.

Different crawlers never wait on each other. The `lock_timeout` is 2 s; a lock wait that exceeds it gets
`503 storage_unavailable`, and the next report covers the period.

### 5.3 Session decision table and the deduplication guarantee

Ingest keeps one row per `(crawler_id, session_id)` (`crawler_telemetry_session`). The row holds:

- `last_seq`, `last_uptime_ms` and `last_received_at`;
- `last_interval_s`, the `telemetry_interval_s` of the last accepted (advancing) report;
- `ended`;
- the last cumulative value of every counter.

**Gap limit:** `G = max(5 × telemetry_interval_s, 15 min)`, using the interval from the report's own `config`. The
decision table uses the incoming report's `G` (its gap, `covered > G`, and the initial `uptime_ms ≤ G`). Liveness
uses each session's own gap limit `G_s = max(5 × last_interval_s, 15 min)` (session admission, below).

| Situation | Result | Effect |
|---|---|---|
| database rate window full (§3.3) | `429` | `reports_rate_limited += 1` only |
| unknown session, `seq = 1`, `uptime_ms ≤ G`, admission allowed (below) | `stored` | delta = the cumulative counters; covered = `uptime_ms`; session row created; `sessions_started += 1` |
| unknown session, `seq = 1`, `uptime_ms > G`, admission allowed | `rebaselined` | session row created; no delta stored. The **gap limit applies to initial reports**: a first report that covers a long time, for example after a pause from process start, is not attributed to one bucket |
| unknown session, `seq > 1`, admission allowed | `rebaselined` | session row created; no delta stored. Ingest never attributes a period it cannot bound by a previous report it stored |
| unknown session, admission refused: 4 live sessions, or 64 retained rows | `refused` | no session row; `reports_refused_sessions += 1` |
| known session, not `ended` and not live, an advancing report (`stored` or `rebaselined` below) while 4 other sessions are live | `refused` | the session row is unchanged, so its deduplication state is kept; `reports_refused_sessions += 1` |
| known session, `ended` | `duplicate` if `seq = last_seq`, else `ended` | no change except `reports_duplicate` or `reports_after_end` |
| known session, `seq = last_seq` | `duplicate` | `reports_duplicate += 1` only |
| known session, `seq < last_seq` | `stale` | `reports_stale += 1` only (its counts are contained in the newer cumulative values) |
| known session, `seq > last_seq`, counters non-decreasing, `uptime_ms > last_uptime_ms`, covered ≤ `G` | `stored` | delta = current − last; `reports_missing += seq − last_seq − 1` |
| known session, `seq > last_seq`, covered > `G` | `rebaselined` | the state advances; no delta stored; the gap stays visible |
| known session, `seq > last_seq`, a counter decreased or uptime did not grow | `rebaselined` | the state is replaced; `counter_resets += 1` (only a defect can cause it) |

A `final = true` report that is `stored` or `rebaselined` sets the session's `ended`.

**Session admission.** This runs under the crawler lock, so it holds across ingest instances.

- A new session is admitted only while the crawler has fewer than **4 live** sessions. A session is live if it is not
  ended and its `last_received_at ≥ received_at − G_s`, by its own last accepted interval, whatever the incoming
  report's interval: sessions with different intervals are each live for their own horizon.
- A new session also needs fewer than **64 retained** session rows for the crawler.
- A known session that is not ended but no longer live (by its own `G_s`) becomes live again only through an
  advancing report, and that report needs the same free live slot. It needs no retained slot, because its row exists. Refused, it changes
  nothing, so the session's deduplication state is kept and the report can be decided again later. Reports that do
  not advance (`duplicate`, `stale`, `ended`) never need a slot.
- At the cap, the new session is **refused, never evicting** a retained row, because eviction would shorten another
  session's replay protection.
- Session rows are deleted only by housekeeping, 48 h after their `last_received_at` (§6.7).
- Retained session state is therefore at most 64 rows per crawler. With about 70 bigints a row is about 0.6 KiB, so
  that is about 40 KiB per crawler, for the crawlers in the registry.

**Deduplication guarantee: 48 hours.**

1. **The guarantee.** Within one session, a report delivered any number of times changes the time series at most
   once, provided every delivery arrives while the session's row is retained.
   - Only a report with `seq > last_seq` stores anything, and it is decided under the crawler lock.
   - Equal or lower sequence numbers are no-ops.
   - Reports after `final` are no-ops.
2. **The horizon.** A session's row is retained for **48 h** after its last advancing report (`last_received_at`).
   The cap refuses new sessions instead of evicting rows, so no row is removed earlier. The guarantee therefore covers
   every duplicate that arrives within 48 h of the session's last advancing report.
3. **Not claimed.** There is no deduplication after the row is pruned. A replayed old report then looks like an
   unknown session:
   - with `seq > 1` it is `rebaselined` and stores nothing itself;
   - with `seq = 1` (if `uptime_ms ≤ G`) it is stored again.

   In both cases the session row is re-created, so replaying *consecutive* old reports of that session stores their
   deltas again: a double count. Neither the protocol nor its sources replay reports that late. The crawler has no
   retry and no queue, a send lasts ≤ 10 s, and a proxy retry happens within seconds. The crawler clock is untrusted
   and is not used to close this gap. The spec states the limit instead of adding more replay protection.
4. **Also not claimed:** any defence against a different process that reuses a session UUID. A random UUIDv4 makes
   that practically impossible.

**Why this satisfies A5.**

- *Missing samples.* A lost or refused report leaves the minutes it would have filled without a row: a gap. The next
  stored report's delta covers the time since the last stored report. It is stored **once**, in the receipt minute,
  with its true counter duration, and never divided among the missing minutes. Beyond `G` it is not stored at all.
- *Fabrication.* No row is written for a minute without a stored report. No delta is stored that is not bounded
  by a stored report of the same retained session or by the process start (subject to the 48 h horizon above).

### 5.4 Advancing reports and the latest snapshot

An **advancing** report is one that is `stored` or `rebaselined`. These are the only reports that move a session's
state forward.

| Data | Updated by |
|---|---|
| time-series rows (minute, 5 min, hour) | `stored` only |
| session row | advancing reports |
| **latest snapshot** (`crawler_telemetry_latest`): configuration, build, gauges' `last`, uptime, session id, `ended`, `last_report_at` (freshness) | advancing reports only, by the ordering of §5.1 |
| receipt diagnostics (`crawler_telemetry_state`): counts per result, `last_received_at`, rate window | every report that reached the transaction |

A duplicate, stale, ended, refused or rate-limited report never changes the snapshot. In particular it never moves
the freshness clock, never revives a stopped crawler and never overwrites a configuration that a newer report set.

### 5.5 Several sessions in one bucket

Every bucket row records which sessions contributed to it, with two columns:

- `session_id`: the session of the first stored report in the bucket;
- `multi_session`: set to true by any later stored report whose session differs from `session_id`.

The upsert sets `multi_session = row.multi_session OR row.session_id <> new.session_id`. This works independently in
the minute, 5-minute and hourly tables, and it is exact for "more than one distinct session": once two are seen, the
flag stays set.

- **Storage.** Counters of all sessions are added, which is correct for the credential's total.
- **Display.** In a bucket with `multi_session` the derived values are ambiguous:
  - Σdelta ÷ Σcounter_ms can be a per-session average instead of a total;
  - gauges mix processes.

  The page therefore **suppresses** rates and every gauge statistic for that bucket, keeps the counts, and shows the
  note `multiple_sessions` (§8.3).
- **Conservative across restarts.** A plain restart inside a bucket (old process gone, new session started) also
  marks it, although nothing overlapped. At minute resolution that suppresses about one minute per restart, and at
  hourly resolution the restart's hour. That is accepted. Ingest does not try to reconstruct whether processes
  actually overlapped.
- **Not distinguished.** Concurrent processes under one credential (a misconfiguration) are not told apart from
  restarts. Both show as `multiple_sessions`, and the live-session limit of 4 still bounds them (§5.3). The receipt
  diagnostics (`sessions_started`, refused sessions) help the operator tell them apart.

### 5.6 What a stored report writes

One transaction, in a fixed order:

1. crawler lock (§5.2);
2. receipt time;
3. rate window;
4. session row lock and decision;
5. for `stored`:
   - upsert the minute, 5-minute and hourly rows of the receipt buckets: counters, `counter_ms`, `reports`,
     `sessions_started`, `gap_reports`, `session_id` / `multi_session`, gauges;
6. latest snapshot (advancing reports);
7. session row;
8. receipt diagnostics;
9. `COMMIT`, then `202`.

Merge rules for every resolution (A8):

- counters, `counter_ms`, `reports`, `sessions_started`, `gap_reports` and gauge `sum` and `n` add, saturating
  (§5.7);
- `multi_session` is set as in §5.5;
- gauge `min` is `LEAST`, gauge `max` is `GREATEST`.

A `gap_report` is a stored report with covered > 1.5 × `telemetry_interval_s`.

### 5.7 Safe arithmetic

All stored integers are `bigint` and non-negative, with **cap C = 2^62**. `LEAST(a + b, C)` is not used, because
`a + b` can overflow before `LEAST` applies. An addition of two values a, b ∈ [0, C] is written as:

```sql
CASE WHEN b > 4611686018427387904 - a THEN 4611686018427387904 ELSE a + b END
```

Because a ≤ C, `C − a ≥ 0` never overflows, and the result is at most C. The handler's SQL is generated from the
inventory, so every addition uses this form. Each bucket counts saturated additions in `saturated`, and the page
marks such a bucket. Rows are protected as follows:

- **Deltas** are computed in Go as `uint64` differences of validated values ≤ C, so they are ≤ C.
- **Gauge values** are ≤ 2^44 and report sums are < 2^57 (§3.1). Bucket sums and `n` saturate at C, so they cannot
  overflow.
- **`counter_ms`** is a sum of covered times, each ≤ 10 years in ms (about 3.2·10^11), and saturates at C.
- **Timestamps.** `received_at − uptime_ms` (session start) stays within ±10 years of the receipt time.
  `clock_skew_ms = sent_at − received_at` is the only **signed** integer. It is bounded by the `sent_at` range and
  is stored as a `bigint` with its own `CHECK (clock_skew_ms BETWEEN -2600000000000 AND 2600000000000)`.
- **`CHECK` constraints** enforce 0 ≤ every stored integer ≤ C (every integer except `clock_skew_ms`), `<g>_min ≤ <g>_max` when `<g>_n > 0`, and the bucket
  alignment. A row that would violate them is refused, so an arithmetic defect cannot write a wrapped value.

Tests cover each bound at C − 1, C and C + 1 (validation refuses above C), saturation in every resolution, and the
`CHECK` refusals (§12).

## 6. Database schema (`magnetico_stats`, one #73 migration)

### 6.1 The migration

- **File:** `internal/opstats/migrations/<UTC timestamp at implementation>__add_crawler_telemetry.go`. Its identifier
  sorts after `2026_11_28_161112__rc2_baseline_magnetico_stats` and is globally unique (D14). Its checksum is added
  to `checksums.txt`.
- **Up:** `schemamig.SQL(...)` with the literal DDL of §6.2: six tables and no secondary index (§6.7). There is no
  procedural code, no function and no backfill.
- **Down:** `schemamig.SQL` with `DROP TABLE` for the six tables. Its `DataLoss` text is "drops every crawler telemetry
  sample, aggregate, session, state and latest snapshot".
- **Rules.** The file refers only to itself and the allowed helpers. `stats_version` stays 1. The migration is
  additive (authoring rule, #73 plan §11).
- **Application:** by ingest at startup, or with `migrate schema up --schema magnetico_stats`. #73's whole-schema
  status applies unchanged (§6.8).

### 6.2 Tables

Fixed-width numerics, timestamps and booleans only, with no `bytea`, JSON, label or foreign key. The single exception
is the five `build_*` `text` columns, each with a grammar `CHECK` (U1, approved). The exact DDL is generated once from
the inventory of §4 and frozen as literals in the migration file. A test compares the DDL with the inventory.

```sql
-- Samples and aggregates: three tables with identical columns; alignment CHECK per resolution.
CREATE TABLE magnetico_stats.crawler_telemetry_minute (            -- also _5min, _hour
  crawler_id       uuid        NOT NULL,
  bucket_start     timestamptz NOT NULL,
  counter_ms       bigint      NOT NULL,   -- Σ counter duration of the stored reports received in the bucket
  reports          bigint      NOT NULL,   -- stored reports received in the bucket (≥ 1)
  sessions_started bigint      NOT NULL,
  gap_reports      bigint      NOT NULL,
  session_id       uuid        NOT NULL,   -- session of the first stored report in the bucket (§5.5)
  multi_session    boolean     NOT NULL,   -- a stored report of another session was merged (§5.5)
  saturated        bigint      NOT NULL,
  -- one bigint per counter of §4 (delta), named as the report key
  -- per gauge of §4: <g>_min bigint, <g>_max bigint, <g>_sum bigint, <g>_n bigint NOT NULL DEFAULT 0
  PRIMARY KEY (crawler_id, bucket_start),
  CHECK (alignment), CHECK (0 <= every bigint <= 4611686018427387904), CHECK (reports >= 1),
  CHECK ((<g>_n = 0 AND <g>_sum = 0 AND <g>_min IS NULL AND <g>_max IS NULL)
      OR (<g>_n >= 1 AND <g>_min IS NOT NULL AND <g>_max IS NOT NULL AND 0 <= <g>_min <= <g>_max <= 2^44 …))
);

-- Per-crawler lock row, rate window and receipt diagnostics (§5.2, §5.4).
CREATE TABLE magnetico_stats.crawler_telemetry_state (
  crawler_id            uuid PRIMARY KEY,
  last_received_at      timestamptz,             -- any processed report (strict ordering, §5.1)
  rate_window_start     timestamptz,             -- minute of the database clock (§3.3), not of the receipt time
  rate_window_reports   bigint NOT NULL DEFAULT 0,
  reports_stored, reports_duplicate, reports_stale, reports_rebaselined, reports_after_end,
  reports_missing, reports_refused_sessions, reports_rate_limited, counter_resets
                        bigint NOT NULL DEFAULT 0  -- all CHECK 0..C
);

-- Deduplication state (§5.3): ≤ 64 rows per crawler, deleted 48 h after last_received_at.
CREATE TABLE magnetico_stats.crawler_telemetry_session (
  crawler_id        uuid        NOT NULL,
  session_id        uuid        NOT NULL,
  first_received_at timestamptz NOT NULL,
  last_received_at  timestamptz NOT NULL,
  last_seq          bigint      NOT NULL,      -- CHECK 1..C
  last_uptime_ms    bigint      NOT NULL,      -- CHECK 1..315576000000
  ended             boolean     NOT NULL DEFAULT false,
  last_interval_s   bigint      NOT NULL,      -- telemetry_interval_s of the last accepted report, CHECK 15..900
  -- one bigint per counter of §4: the last cumulative value (c_<key>), CHECK 0..C
  PRIMARY KEY (crawler_id, session_id)
);

-- Latest snapshot per crawler (A10), written by advancing reports only (§5.4).
CREATE TABLE magnetico_stats.crawler_telemetry_latest (
  crawler_id         uuid        PRIMARY KEY,
  last_report_at     timestamptz NOT NULL,   -- received_at of the newest advancing report (freshness)
  session_id         uuid        NOT NULL,
  seq                bigint      NOT NULL,
  session_started_at timestamptz NOT NULL,   -- received_at − uptime_ms
  uptime_ms          bigint      NOT NULL,
  clock_skew_ms      bigint      NOT NULL,   -- signed: sent_at − received_at; own CHECK ±2,600,000,000,000,
                                             -- excluded from the 0..C rule that covers every other integer
  ended              boolean     NOT NULL,
  build_version text NOT NULL CHECK (build_version ~ '^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$'),
  build_commit  text NOT NULL CHECK (build_commit  ~ '^([0-9a-f]{7,40}|unknown)$'),
  build_go      text NOT NULL CHECK (build_go      ~ '^go[0-9][0-9a-z.+-]{0,31}$'),
  build_os      text NOT NULL CHECK (build_os      ~ '^[a-z0-9]{1,16}$'),
  build_arch    text NOT NULL CHECK (build_arch    ~ '^[a-z0-9]{1,16}$'),
  -- one column per config key of §4.9 (bigint / boolean; log_level smallint 0..3)
  -- per gauge of §4: <g>_last bigint NULL (NULL = not measured), CHECK 0..2^44
);
```

That is six tables:

- three time-series tables: `crawler_telemetry_minute`, `crawler_telemetry_5min` and `crawler_telemetry_hour`;
- `crawler_telemetry_state`;
- `crawler_telemetry_session`;
- `crawler_telemetry_latest`.

### 6.3 Counter duration, report counts and gauge samples

The series store what was observed. They do **not** claim exact wall-clock coverage of a bucket.

- **Counter duration (`counter_ms`).** A bucket holds the counter deltas of the stored reports **received** in it.
  Their intervals end inside the bucket but may begin before it. `counter_ms` is the sum of their lengths, which can
  exceed the bucket length.
- **Rate.** The rate of a counter over one or more buckets is Σdelta ÷ (Σ`counter_ms` ÷ 1000). It is the average rate
  over the **observed report intervals** attributed to those buckets. It is not necessarily the throughput within the
  buckets' wall-clock windows, although over a range much longer than one interval the two converge. It is
  unavailable when Σ`counter_ms` = 0 and suppressed when `multi_session` is set (§5.5).
- **Report counts.** `reports` and `gap_reports` say how many stored reports a bucket holds and how many of them
  spanned a gap (covered > 1.5 × interval).
- **Missing buckets.** A bucket without a stored report has no row and is drawn as a gap. A gap-spanning report's
  counts appear in its receipt bucket with the note `spans_gap`, and the missing buckets before it stay gaps.
- **Gauge samples.** A bucket's gauge statistics describe the `<g>_n` samples the crawler took during the attributed
  report intervals. This is independent of `counter_ms`.
  - For a 1 Hz gauge the page states the sample count and flags a bucket where `n ÷ (counter_ms ÷ 1000) < 0.9`
    (missing samples: short intervals, a starved sampler, the cap).
  - For report-time gauges the page says "n samples taken at report time".
  - `<g>_n = 0` means the gauge was not measured, and nothing is drawn.

### 6.4 Derived values (never stored)

| Value | Formula | Suppressed when |
|---|---|---|
| rate | Σdelta ÷ Σcounter_ms | Σcounter_ms = 0; `multi_session` |
| gauge mean / min / max | Σsum ÷ Σn; LEAST; GREATEST | n = 0; `multi_session` |
| saturation | `leech_active` mean and max ÷ current `leech_max_active` | as gauges |
| queue fill | (`queue_bytes` + `quarantine_bytes`) ÷ current `queue_max_bytes` | as gauges |
| CPU cores | Δ`cpu_ms` ÷ `counter_ms` | as rates |

Saturation and fill use the *current* limit from the latest snapshot (A10 keeps no history), and the page labels them
"against the current limit".

### 6.5 Privacy (scope: telemetry data)

The privacy rules and their tests cover the **telemetry data**: the report format, the six telemetry tables, the
telemetry JSON route and the telemetry sections of the crawler page.

- No telemetry column, report field or series value holds a payload, info hash, name, path, address, URL, credential
  or digest. The column-type pin allows only `uuid`, `timestamptz`, `bigint`, `smallint` and `boolean`, plus the five
  `build_*` `text` columns.
- The report has no string field outside `build`.
- The crawler page keeps showing the **existing authorised registry and activity information** of web-v1 §6.1.2 and
  statistics-v1 §10: the name, the registry dates, and `crawler_activity` with its last address. Telemetry never adds
  an address. `crawler_activity` stays updated by delivery only (U10). The tests therefore assert "no address *from
  telemetry*", not "no address on the page".

### 6.6 Growth (approved estimate; measured in the plan)

A row has 59 counters, 15 gauges × 4 columns and 9 bookkeeping columns (including `session_id` and `multi_session`), about 130 bigint columns or about 1.1 KiB.

| Table | Size per crawler |
|---|---|
| minute (30 d) | ~46 MiB |
| 5 min (365 d) | ~110 MiB |
| hour | ~9 MiB per year, kept indefinitely |
| session, state, latest | ≤ 45 KiB together |

That is about 155 MiB steady state per crawler, plus about 9 MiB per year. Revision 1 estimated about 150 MiB, which
the owner approved (U13).

### 6.7 Retention and housekeeping (separate from the statistics flush)

Telemetry housekeeping is a goroutine of the telemetry subsystem in ingest:

- **Own resources.** It has its own timer (every 10 min ± 1 min of jitter) and the telemetry pool's reserved
  connection. It never runs inside, waits for, or depends on the statistics flush, and the flush never depends on
  it.
- **One pruning batch at a time, across instances.** Each batch is its own short transaction, and its first
  statement is `pg_try_advisory_xact_lock(advisory.TelemetryHousekeeping)`, a new key in `internal/advisory`.
  - The lock is transaction-scoped, so it lasts exactly as long as the batch and is released by its `COMMIT` or
    `ROLLBACK`, including on a lost connection. No session-level lock exists and no release path is needed.
  - When the try-lock fails, another instance is pruning: the batch does nothing, and the pass ends.
  - Two instances can therefore interleave passes but never run batches at the same time. `SKIP LOCKED` would make
    concurrent batches harmless anyway; the lock only avoids duplicate work.
- **Bounded, non-blocking batches.** Each batch is one transaction:

  ```sql
  BEGIN;
  SELECT pg_try_advisory_xact_lock(<TelemetryHousekeeping>);   -- false: COMMIT and end the pass
  SET LOCAL lock_timeout = '1s'; SET LOCAL statement_timeout = '5s';
  DELETE FROM magnetico_stats.crawler_telemetry_minute
   WHERE ctid = ANY (ARRAY(SELECT ctid FROM magnetico_stats.crawler_telemetry_minute
                            WHERE bucket_start < now() - interval '30 days'
                            LIMIT 1000 FOR UPDATE SKIP LOCKED));
  COMMIT;
  ```

  The same applies to `_5min` (365 days) and `_session` (`last_received_at < now() − 48 h`). At most 20 batches per
  table per pass, under a 10 s pass deadline. A backlog continues at the next pass. `SKIP LOCKED` means a row locked
  by a report transaction is never waited for.
- **Never pruned.** Hourly, state and latest rows are never pruned (A7, U5).
- **Independent of statistics.** A housekeeping failure is logged once per state and does not change the readiness of
  telemetry or of the statistics.
- **No secondary index.** The retention predicate scans the table. The plan measures that scan (C7), and a
  `bucket_start` index is added before the migration is published if a pass misses its deadline.

### 6.8 Readiness, pending migrations and privileges

- **#73 unchanged.** `magnetico_stats` is *up* only when its history equals the binary's migration list. While the
  telemetry migration is pending (`…_SCHEMA_AUTO_MIGRATE=false`), or failed, or the history is from a newer release,
  the **whole schema** is not up. Ingest then disables the ingest statistics (D7, as today), and telemetry answers
  `503 telemetry_unavailable`. Web shows the whole statistics section as *pending* or *unavailable*, as #73 specifies.
  Telemetry adds no partial-schema state and does not weaken that contract.
- **Separate readiness inside an up schema.** With the schema up, ingest evaluates two independent states:
  - *statistics ready*: the kill switch is off and `MissingPrivileges(RoleIngest, GroupStatistics)` is empty;
  - *telemetry ready*: the kill switch is off and `MissingPrivileges(RoleIngest, GroupTelemetry)` is empty, and the
    telemetry store is not in its failure backoff.

  A missing telemetry privilege or a failing telemetry write disables **only telemetry**. The ingest statistics
  writer keeps running, and the reverse also holds. Web does the same for reading: the telemetry status is separate
  from the dashboard's statistics status (U6).
- **Bounded evaluation.** One readiness evaluation (the #73 status and the privilege check) is bounded at 2 s. A
  timeout is transient: the report gets `telemetry_unavailable` (60 s) and the store enters its failure backoff
  instead of caching a verdict. Every rollback runs on its own fresh 2 s deadline.
- **Ingest shutdown.** Housekeeping is cancelled together with the consumer and the HTTP server and must have
  returned by the end of the handlers' grace. It adds nothing to the worst-case shutdown; if it has not returned it
  is abandoned like any other stuck goroutine.

## 7. Crawler behaviour

### 7.1 Configuration (U11, approved)

| Option | Env / YAML / flag | Default | Validation |
|---|---|---|---|
| reporting interval | `MAGNETICO_CRAWL_TELEMETRY_INTERVAL`, `telemetryInterval`, `--telemetry-interval` | `60s` | `15s` ≤ value ≤ `15m` |
| disable telemetry | `MAGNETICO_CRAWL_TELEMETRY_DISABLED`, `telemetryDisabled`, `--telemetry-disabled` | `false` | boolean |

Telemetry uses the existing ingest URL and token.

### 7.2 Collection

- Sources are atomics or existing accessors. No lock is added to a hot path.
- **Sampler goroutine.** Every second on the monotonic clock it reads `Sink.Active()`, the precheck buffer length and
  the delivery-health flag. It adds them to fixed accumulators under a small mutex that is held for nanoseconds.
  An accumulator stops adding after 7,200 samples per report, which happens only during long pauses, and keeps the
  min and max of the samples it took.
- **At build time** the reporter swaps the accumulators and reads `crawlqueue.Stats()`, `runtime/metrics`,
  `getrusage` and `/proc` once.
- **Fixed memory.** There is one report struct of about 4 KiB encoded, and no per-hash or per-peer state.

### 7.3 Reporter model

There are exactly two goroutines, both owned by `telemetry.Run` and both stopped by its context:

1. the **sampler** (§7.2);
2. the **reporter**, which works as follows:
   - A ticker fires every interval on the monotonic clock. The first tick comes one interval after start.
   - **States:** *running* or *paused until t*.
   - **On a tick while paused:** `telemetry_paused_ticks += 1`, and nothing is built.
   - **On a tick while running:** the reporter builds a report, increments `seq`, and **sends it synchronously**
     with a 10 s timeout. 10 s is less than the minimum 15 s interval, so a send always finishes before the next
     tick and requests never overlap. `time.Ticker` drops ticks that fall during a send; none are due at these
     bounds.
   - **On a non-`202` result:** `telemetry_failed += 1`, and the report is dropped. There is no retry and no queue
     (A3). Statuses that call for a pause set *paused until* (§3.2), and one warning is logged per cause and hour.
   - **Interval:** `interval_ms` is the monotonic time since the previous transmitted report, or since start.
     Pauses therefore lengthen the next report's interval, and ingest's gap limit decides whether its delta is stored
     (§5.3).

**Shutdown.** The crawl command calls `telemetry.Shutdown(final)` after `Pipeline.Stop` returns. Telemetry keeps
reporting periodically while the pipeline stops.

1. The context is cancelled, which also cancels an in-flight request.
2. `Shutdown` waits for both goroutines. They return promptly, because every blocking call takes the context.
3. Unless telemetry is disabled or paused, it builds and sends one report with `final: true` and a 2 s deadline.

The bound is 2 s plus the goroutine return. A test pins ≤ 2.5 s with an endpoint that hangs. The crawler's documented
worst-case shutdown grows by 2.5 s (crawler-ingest-delivery-v1 §8 amendment). A final report that fails is dropped,
and the page shows "not reporting" after the stale window instead of "stopped".

Log lines carry status, code and counts only.

### 7.4 Interference guarantees (A11)

Telemetry can affect crawling or delivery only through CPU and one request per interval on the shared transport.
These tests pin it:

- ingest telemetry failing, hanging or missing does not change the DHT result rate or delivery throughput;
- a hanging endpoint does not delay shutdown beyond the documented bound plus 2.5 s (plan C1).

## 8. Administrative UI

### 8.1 Routes (read-only, `Admin` / `AdminJSON`, `GET` only)

*Amendment (#94, 0.9.0):* the telemetry routes stay read-only. The crawler page additionally offers the
registry changes of `web-v1.md` §6.1.3 (their own `POST` routes), and accepts `done`, the notice of such a
change, next to `view`.

| Route | Content |
|---|---|
| `GET /admin/crawlers` | the existing list, plus the columns **Telemetry** (state of §8.4, with age) and **Version** |
| `GET /admin/crawlers/{id}` | the crawler page (§8.2). `{id}` is a canonical UUID; anything else is `400`, and an unknown id is `404` |
| `GET /admin/api/crawlers/{id}/series?group=&range=&end=` | JSON for one chart group (§8.3). Parameters are parsed strictly. `200` is a successful read; a series without observations (every value `null`) means nothing was reported in the window. Telemetry that cannot be read (schema not up, telemetry privileges missing, a read failure or timeout) is `503` with a controlled Problem (`temporarily-unavailable`, title "Crawler telemetry unavailable", `Retry-After`), never an empty `200`, unless the cache holds a series of the same query: that last-known-good series is served with `freshness.stale = true` and its `fetched_at`. The statistics series route (`/admin/api/series`) is unchanged |

### 8.2 Crawler page

A summary line under the crawler's name, three views chosen by `?view=` (`overview`, the default, `charts`,
`details`; an unknown or repeated value, or any other parameter, is `400`), and the footer. Each view is its own
page. The state, the headline values and every value of the Details view are rendered by the server; the charts, the
sparklines and the pipeline are drawn by JavaScript, and without it the page says so and points to the Details view.

1. **Summary line.** The activity state, the time of the last activity, the telemetry state (§8.4), the uptime, the
   version and the last address (§6.5). Every state is text; a colour only accompanies it.
2. **Overview.**
   - The note about `multi_session` buckets of the last 24 h ("contributions from several sessions: restarts, or
     more than one process using this crawler's credential").
   - **Headline values** (tiles): the rates of the newest minute bucket that is neither suppressed nor empty
     (DHT results, metadata retrieved, records appended, records acknowledged, CPU) and the last gauges (queued
     records, oldest queued record, retrieval saturation, resident memory), each labelled with its time. A value
     that was not measured is a dash, never zero. Each tile may show its last hour as a line drawn from the series
     route (decoration, hidden from assistive technology).
   - **Pipeline:** a table of the steps a hash passes (DHT results; admitted by the precheck, which is missing plus
     the fail-open admitted; retrieval started; metadata retrieved; appended to the queue; acknowledged), each with
     its count over the chosen range (hour, day or week, default day), its share of the step before and what left
     the flow on the way. The counts are sums of the per-bucket counts of the series route (§8.3); a gap adds
     nothing and a step without observations is a dash. The page says that the steps are not strictly conserved;
     only the precheck's own counts are (§4.2).
3. **Charts.** One uPlot chart group per §8.3, each a collapsible section (open by default; the choice is
   remembered by the browser) with a range selector and older/newer navigation. A group's heading carries a problem
   badge (§8.3).
4. **Details.**
   - Registry and activity (§6.5).
   - Telemetry state: the freshness state with the age of the last advancing report, the uptime and session start,
     the clock skew when it exceeds 5 s, the receipt diagnostics (stored, duplicate, stale, rebaselined, after end,
     missing, refused sessions, rate-limited, counter resets) and the `multi_session` note.
   - Version and configuration: the latest snapshot, labelled "as reported at …".
   - Current values: the rates of the newest usable minute (counters without activity are left out) and the
     snapshot's gauge `last` values, by chart group, each labelled with its time.

### 8.3 Chart groups, ranges and resolution (A9, U8)

| Range | Source table | Points | `end` moves by, back to |
|---|---|---|---|
| hour | minute | 60 | 1 hour, 30 days |
| day | minute | 1,440 | 1 day, 30 days |
| week | 5 min | 2,016 | 1 week, 365 days |
| month | hour | ~720 | 1 month, unbounded |
| year | hour | ~8,760 | 1 year, unbounded |

Ranges are rolling windows ending at `end` (default now), aligned to the source resolution. The chart groups are
unchanged from revision 1:

- DHT;
- prechecks, now drawn with the disjoint counters of §4.2: sent hashes stacked existing / missing / unknown-response /
  failed / cancelled, and unsent fail-open as its own line;
- retrieval;
- local queue;
- delivery;
- egress;
- runtime;
- telemetry.

**Display rules:**

- A bucket without a row is a gap, never zero. A gauge with `n = 0` is missing.
- Rates are Σdelta ÷ Σcounter_ms (§6.3). The axis and tooltip say "per second, over observed intervals".
- **Notes per bucket:**
  - `spans_gap`: `gap_reports > 0`;
  - `open`: the newest bucket, which can still receive reports;
  - `session_started`: `sessions_started > 0`;
  - `multiple_sessions`: rates and gauges suppressed, counts shown;
  - `sparse_samples`: 1 Hz sample density < 0.9, or no sample;
  - `saturated`: `saturated > 0`.
- Cached or stale data says so, with its fetch time, on every chart.
- **Markers:** a bucket with the note `session_started` (`sessions_started > 0`: a new session's first report was
  stored in it) is marked on every plot of the group with a solid vertical line, a bucket with `spans_gap` with a
  dashed one (a bucket with both shows the session start). A key under the plots names the kinds that occur, and
  the text table lists both notes, so a marker is never the only way to find one.
- **Problem badge:** a line the inventory flags as a problem (the JSON field `alert`) is one whose non-zero count
  is not a normal load effect: UDP read and write errors; failed and dropped precheck requests and results;
  retrieval drops at a full local queue; invalid, too large, failed, dropped and refused records; failed
  checkpoints; retryable, ambiguous, unauthorised and unrecognised delivery failures, guard trips and outages;
  failed telemetry sends. A group whose flagged lines are not zero anywhere in the shown range names them in its
  heading ("N problems in this range: …"), also while it is collapsed. A gap is neither a problem nor zero. The
  leech limit and the egress filter doing their work are not flagged.

### 8.4 Freshness of a crawler's telemetry (precedence)

The state is taken from the latest snapshot, which only advancing reports write (§5.4). It is evaluated in this
order, and the first match wins:

| # | State | Condition |
|---|---|---|
| 1 | unavailable | the telemetry tables cannot be read (privileges, or no answer within the 1 s telemetry read bound of §8.5), or the statistics schema is pending or unavailable (§6.8) |
| 2 | no telemetry | no latest row (never reported; for example a crawler older than this feature) |
| 3 | stopped | the snapshot's `ended` is true: the newest advancing report was a final report. A later report of the ended session is `ended` and changes nothing. A newer *session's* advancing report replaces the snapshot, so the state leaves "stopped" |
| 4 | reporting | age ≤ 2 × `telemetry_interval_s` + 30 s |
| 5 | stale | age ≤ 15 min |
| 6 | not reporting | otherwise |

Ages use `last_report_at`, the database clock, against the web's database `now()`, so the web host clock plays no
part.

### 8.5 Read model, cache and degradation

- The read model lives in `internal/web/admin/stats`. Its cache holds 60 s entries per `(crawler, group, range, end)`
  under the existing immutable-cache rules.
- Queries select only the needed columns, through the primary key.
- Telemetry status is separate from the dashboard's statistics status, inside an up schema (§6.8): it is the #73
  whole-schema status plus `SELECT` on the telemetry group, and grants on the statistics tables play no part. When
  the schema is not up, the whole statistics section follows #73.
- **Independent bounds.** On the crawler list and page the telemetry reads run on their own 1 s bound inside the
  cached load. A failure or timeout shows telemetry as *unavailable* with a reason and keeps the registry and the
  activity. In the other direction the activity (`crawler_activity`) is read on its own 1 s bound; if that fails, the
  registry is read again without activity, so locked or failing statistics tables never hide the telemetry.
- The web role needs `SELECT` on the six tables. The documented `GRANT SELECT ON ALL TABLES IN SCHEMA
  magnetico_stats` covers them when it is run after the migration, or `ALTER DEFAULT PRIVILEGES` covers them in
  advance (U6).

## 9. Failure handling

| Event | Behaviour |
|---|---|
| ingest unreachable, `5xx`, timeout | the report is dropped (`telemetry_failed`); ingest sees a sequence gap, then the next report's delta (or a rebaseline beyond `G`) |
| older ingest (`404`/`405`) | one warning; 1 h pause; delivery unaffected |
| schema absent, pending or unavailable; kill switch | `503 telemetry_unavailable`; the ingest statistics follow #73 and D7 unchanged |
| telemetry privileges missing, telemetry store failing | `503 telemetry_unavailable`; the ingest statistics are unaffected (§6.8) |
| telemetry transaction fails, lock timeout, 5 s deadline | `503 storage_unavailable`; rollback; state unchanged |
| ambiguous commit | the crawler counts a failure and moves on. If the commit applied, the next report's delta is relative to it; if not, relative to the previous state. No double count, no lost total |
| rate limit (either level) | `429`; the crawler pauses for `Retry-After` |
| telemetry slots full | `503 busy` before authentication |
| PostgreSQL unavailable | as above. Telemetry holds no connection from the submit or existence pools. Authentication behaves as for delivery |
| crawler restart | a new session; `sessions_started` marks it; the bucket of the restart is `multi_session` (conservative, §5.5) |
| ingest restart, several instances | state in PostgreSQL; the crawler lock serialises; one clock (the database's) |
| crawler clock wrong | buckets and deduplication are unaffected; the skew is shown (signed) |
| database clock steps back | receipt times stay strictly increasing per crawler (§5.1) |
| two processes, one credential | counts are kept; buckets are `multi_session`; derived values are suppressed; at most 4 live sessions |
| replay after the session row is pruned (more than 48 h after the session's last advancing report) | outside the deduplication guarantee: consecutive old reports can be counted again (§5.3); no such replay source exists in the protocol |
| crash loop beyond 64 retained sessions in 48 h | new sessions are `refused` (counted, shown) until rows expire; delivery unaffected |
| housekeeping fails or is skipped | logged once per state; retried at the next pass; no effect on reports or statistics |

## 10. Bounded resource usage

| Resource | Bound |
|---|---|
| crawler memory | one report and three 1 Hz accumulators, constant |
| crawler goroutines | 2 (sampler, reporter) |
| crawler network | one request of about 4 KiB per interval (≥ 15 s), sent synchronously, ≤ 10 s, never overlapping |
| ingest handler concurrency | 2 slots, taken before authentication |
| shared authenticator | ≤ 2 of 8 query slots, ≤ 2 of 64 pending digests, ≤ 2 of 1,024 waiters |
| per-crawler request rate | in process: burst 8, 16 per minute per instance (map ≤ 4,096 entries); database: 16 accepted per minute per crawler across instances |
| ingest connections | dedicated pool of 3 (2 handlers, 1 housekeeping); 5 s transaction deadline; 2 s lock timeout |
| ingest memory per request | ≤ 16 KiB body plus a fixed struct |
| database rows per crawler | 43,200 minute, 105,120 5-minute, 8,760 hourly rows per year, ≤ 64 session rows, 1 state and 1 latest row; bounded by the registry, never by traffic |
| housekeeping | one batch at a time across instances (transaction-scoped try-lock per batch); ≤ 20 × 1,000-row batches per table per pass; 10 s deadline; `SKIP LOCKED` |

## 11. Compatibility and upgrade

| Combination | Behaviour |
|---|---|
| new crawler → old ingest | `404`, one warning per hour, delivery unchanged |
| old crawler → new ingest | no telemetry; the page says "no telemetry" |
| new ingest, `magnetico_stats` absent | `503 telemetry_unavailable`; the page says statistics are not initialised (as today) |
| new ingest, telemetry migration pending (`…_SCHEMA_AUTO_MIGRATE=false`) | the whole statistics schema is not up (#73): ingest statistics disabled (D7), telemetry `503` until `migrate schema up` |
| new web, `magnetico_stats` history without the telemetry migration | the whole statistics section is *pending* (#73), until ingest applies it |
| old web, new `magnetico_stats` history | statistics *unavailable* until web is updated (#73) |
| rollback | `migrate schema down <id>` drops the telemetry tables (data loss stated); an older ingest then runs |
| report format v2 later | ingest accepts every version it knows; documented order: ingest first, then web and crawlers (U7) |

The crawler's delivery protocol, the record format, the ingest queue, `magneticod`, `magnetico_ingest` and the
existing statistics tables are unchanged.

## 12. Tests (acceptance)

These are listed per plan step in the implementation plan. They must cover:

- **Protocol:**
  - strict decoding;
  - every bound of §3.1 at, below and above its limit (`seq`, `uptime_ms`, `interval_ms`, `sent_at`, counters at
    C − 1, C, C + 1; gauges at 2^44 ± 1; `n` at its limits; `sum` against `min·n` and `max·n`, including the
    128-bit check);
  - 1 Hz gauges as `null`, including a final report with an interval under 1 s; report-time gauges never `null`
    unless optional;
  - grammars, status codes, error bodies;
  - the order of checks, with the slot before authentication and the body unread before authentication;
  - the body limit;
  - `503 busy` with both slots taken, showing that the authenticator was not called;
  - `429` from the in-process limiter, with no database contact;
  - `telemetry_unavailable` for each cause.
- **Session semantics:**
  - every row of the decision table;
  - `final` followed by a later report of the same session (`ended`, snapshot unchanged).
- **Concurrent session admission:**
  - five sessions of one crawler started concurrently through two ingest instances: exactly 4 admitted, 1
    `refused`;
  - the retained cap at 64 refuses instead of evicting;
  - two instances receiving the same report concurrently count it once.
- **Stale snapshot overwrites:** a duplicate, a stale report, a report after end, a refused report and a rate-limited
  report, each carrying different configuration, build and gauges, leave the latest snapshot and the freshness byte
  for byte unchanged. Advancing reports from two sessions update it in strictly increasing `received_at` order,
  including after a simulated database clock step back.
- **Deduplication horizon:**
  - every duplicate or stale delivery up to 48 h after the session's last advancing report is a no-op, including
    after ingest restarts;
  - after the row is pruned, a replayed `seq > 1` report alone gives `rebaselined`;
  - a test **documents the stated limit**: a replay of consecutive old reports after pruning is counted again. The
    test fails if the implementation silently claims more, or loses data within the horizon;
  - `sent_at` (any value in range) never changes a decision;
  - an initial report with `uptime_ms > G` gives `rebaselined`.
- **Conservation property:** ≥ 10,000 random sequences of loss, duplication, reordering, restarts and pauses, with
  every delivery inside the 48 h horizon. Σ stored deltas never exceeds the true counts of the periods they cover, and equals them when nothing
  was rebaselined. No minute without a stored report has a row.
- **Time series:**
  - a gap-spanning report puts its counts and `counter_ms` into its receipt bucket only, creates no row for missing
    minutes and sets `gap_reports`;
  - rates over observed intervals (Σdelta ÷ Σcounter_ms) across buckets;
  - **multi-session buckets at each resolution**:
    - two sessions in one minute set `multi_session` in that minute, its 5-minute bucket and its hour;
    - two sessions in different minutes of one hour set it in the hour only;
    - a restart sets it conservatively;
    - the reader suppresses rates and gauges, and counts stay exact;
  - gauge sample counts and the sparse-samples note.
- **Overflow boundaries:** saturating additions at C in every resolution (counters, `counter_ms`, gauge `sum` and
  `n`); `saturated` set; `CHECK` refusals of out-of-range rows; delta computation at C. `clock_skew_ms` accepts
  negative values down to −2.6·10^12 and refuses values beyond ±2.6·10^12.
- **Housekeeping isolation:**
  - a pass with the statistics flush blocked (statistics tables locked) still completes, and a flush with
    housekeeping blocked still completes;
  - `SKIP LOCKED` skips rows a report transaction holds;
  - two instances: never two batches at once; the per-batch transaction-scoped try-lock is released at `COMMIT`,
    at `ROLLBACK` and on connection loss (no lingering lock);
  - bounded batches and deadline;
  - backlog continuation;
  - hourly, state and latest rows kept.
- **Readiness isolation:**
  - a missing telemetry privilege, or telemetry writes failing, leaves the ingest statistics writing;
  - a missing statistics privilege leaves telemetry working;
  - a pending telemetry migration disables both and makes web show *pending* (the #73 contract).
- **Migration:**
  - up, down, up on PostgreSQL 17 (CI);
  - focused local validation on PostgreSQL 16 (up, down, up, and the RC2 adoption followed by this migration);
  - checksum and repocheck rules.
- **Privacy (telemetry data):**
  - the column-type pin;
  - the report struct has no string field outside `build`;
  - the telemetry JSON and telemetry page sections contain no address, URL or path;
  - log lines carry no body or token;
  - the existing registry and activity fields stay visible.
- **Crawler:**
  - collector against the inventory;
  - precheck conservation identities, including fail-open batches during the pause and failed and cancelled
    requests;
  - `delivery_oldest_age_s` cleared on acknowledgement or quarantine of the head, `null` when the queue is empty,
    correct after a long backoff;
  - `seq` unchanged by paused ticks and incremented by failed transmissions;
  - pauses and `Retry-After` bounds;
  - no overlapping sends;
  - accumulator cap;
  - shutdown ≤ 2.5 s with a hanging endpoint;
  - disabled sends nothing.
- **Interference (A11):** plan C1 and C2.
- **Web:**
  - access classes, `400`, `404`;
  - gaps are not zero;
  - notes and suppression;
  - freshness precedence for each row of §8.4;
  - degradation;
  - real-browser render (Task 09B method).
- **Documentation:** the metric names in the spec, the inventory, the DDL and the report struct agree.

## 13. Amendments to existing documents (applied with the implementation)

| Document | Change |
|---|---|
| `docs/specs/crawler-telemetry-v1.md` | new: this specification, normative |
| `docs/specs/statistics-v1.md` | §1: crawler telemetry is covered by its own contract. §6: the six tables. §8: telemetry readiness is separate from statistics readiness inside an up schema. §10.1: the `build_*` exception (U1). §3: the authentication counters include telemetry requests (U12) |
| `docs/specs/crawler-ingest-delivery-v1.md` | §5: the third endpoint, its codes including `429`, its slot taken before authentication. §8: crawler shutdown + 2.5 s. §10: the two crawl options. §14: `/metrics` stays post-release |
| `docs/specs/web-v1.md` | §6.1 route table: the crawler page and its JSON route. §2.7: `SELECT` on the telemetry tables |
| `AGENTS.md` | the statistics privacy rule names the `build_*` exception; telemetry must never affect crawling, ingestion or the ingest statistics; the new advisory key |
| `internal/advisory` | `TelemetryHousekeeping` key |
| `docs/operator-statistics.md`, `docs/crawler.md`, `docs/web-deployment.md` | reading the crawler page; the crawl options; the grant note |
| `docs/projects_differences.md` | centralised authenticated crawler telemetry (table, rationale, diagram, date) |
| `docs/wip/README.md` | the index row |

## 14. Decision record and remaining trade-offs

### 14.1 Approved in revision 1 (owner)

| # | Decision |
|---|---|
| U1 | Five grammar-checked `build_*` `text` columns in `crawler_telemetry_latest`, as a second pinned exception |
| U2 | Synchronous write, one transaction per report, on a dedicated pool (revision 2: 3 connections, one reserved for housekeeping) |
| U3 | Gap limit `G = max(5 × interval, 15 min)`, beyond which a delta is not stored (revision 2: applied to initial reports too) |
| U4 | Configuration as numbers, booleans and list counts |
| U5 | Telemetry of a disabled crawler is kept; orphans are not shown |
| U6 | Separate telemetry status; documented grant and `ALTER DEFAULT PRIVILEGES` |
| U7 | Strict `v`; ingest first; 1 h pause on `unsupported_version` |
| U8 | Rolling ranges ending at `end` |
| U10 | Telemetry does not update `crawler_activity` |
| U11 | Interval 15 s–15 min and a separate disable switch |
| U12 | The authentication counters include telemetry; other statistics counters do not |
| U13 | Retention per A7 and the ~150 MiB per crawler estimate |
| U14 | The statistics kill switch also disables telemetry |
| U9 | Approved with corrections, applied in revision 2: §5.2, §5.3, §5.5, §8.3 |

### 14.2 Revision-2 choices made to satisfy the review, with what they cost

| # | Choice | Cost and alternatives |
|---|---|---|
| R1 | 2 telemetry slots, taken before authentication (revision 1: 4 after) | Bounds telemetry's share of the shared authenticator without changing `crawlerauth`. Throughput is about 2 reports per transaction time, hundreds per second, far above the registry's need. The alternative is a telemetry lane inside the authenticator: more code in a security component |
| R2 | One per-crawler lock row for every report | Serialises one crawler's reports, which are at most 16 per minute. This makes the session limit, cap, rate window and snapshot order atomic across instances. The alternative is advisory locks keyed by crawler, which need a key-derivation scheme outside the advisory registry's fixed keys |
| R3 | PostgreSQL clock for receipt times, strictly increasing per crawler | One clock across instances and a total snapshot order. A backward database clock step bunches reports into the latest minute instead of creating gaps |
| R4 | Retained-session cap 64, refusing new sessions instead of evicting | Makes the 48 h deduplication guarantee unconditional. A crawler that restarts more than 64 times in 48 h, sending at least one report each time, loses telemetry of later sessions until rows expire. That is shown, and delivery is unaffected. The alternative, evicting the oldest non-live row, keeps telemetry flowing but shortens replay protection for the evicted session |
| R5 | *Revision 3:* an explicit 48 h deduplication guarantee; no clock window, and the crawler clock is not used | Simple, and it states the real limit: consecutive old reports replayed after pruning can be counted again. The protocol has no source of such late replays. Revision 2's clock window was removed because it did not close this case and relied on an untrusted clock |
| R6 | Per-crawler rate limit of 16 per minute in the database plus a burst-8 bucket in process | The database limit holds across instances, and the in-process bucket keeps abusive requests off the database. A legitimate setup never reaches it, since one session at 15 s sends 4 per minute. The cost is one map of ≤ 4,096 entries per instance |
| R7 | *Revision 3:* no `observed_ms` and no retrospective `UPDATE`s; counter duration, report counts, gauge sample counts, missing buckets and gap notes only | One write per resolution per report. No exact wall-clock coverage is claimed, and the newest bucket is labelled open |
| R8 | *Revision 3:* `multi_session` per bucket, independently at each resolution (`session_id` of the first contributor plus a flag); counts kept, derived values suppressed | Two columns and one expression. Restarts suppress their own bucket conservatively, and concurrent processes are not told apart from restarts. Per-session series or overlap reconstruction would be exact but much more complex |
| R9 | New disjoint precheck counters for telemetry; existing counters unchanged | Exact conservation without changing the #70 summary line. The cost is seven new counters. Changing `PrecheckUnknown` itself would also change the summary's meaning |
| R10 | Synchronous send per tick (10 s timeout < 15 s minimum interval) | No overlap and no skip logic. A send can delay the next tick by up to 10 s; the interval measures the true time |

### 14.3 Remaining open points

Both are measured in the implementation report:

- the retention scan without a time index (C7);
- the actual row width against the estimate (C6).

## 15. Implementation record (how the approved text was settled)

| # | Point | Settled as |
|---|---|---|
| I1 | `log_level` on the wire | An integer code 0–3 (`debug`, `info`, `warn`, `error`), because the format has no string outside `build` (§3.1, §6.5). The column is `config_log_level smallint` |
| I2 | Configuration bounds of options that `opflags` does not bound (`leech_deadline_s`, `leech_max_n`, `max_rps`, `indexer_max_neighbors`, the list counts) | 0 ≤ value ≤ C. The bounded ones follow `opflags`: `telemetry_interval_s` 15–900, `leech_max_active` 1–4096, `queue_max_bytes` 1–C, `summary_interval_s` 10–86,400 |
| I3 | Column names | Counters keep the report key; gauges `<g>_min`, `<g>_max` (both `NULL` while `<g>_n = 0`, both explicitly non-`NULL` by the CHECK when `<g>_n > 0`), `<g>_sum`, `<g>_n`; the session's last values `c_<key>`; the snapshot's configuration `config_<key>` and gauges `<g>_last` |
| I4 | Status inputs of the telemetry privilege group | The telemetry group needs DML (ingest) or `SELECT` (web) on the six tables plus `SELECT` on `schema_migrations` and `stats_version`, which every status check reads |
| I5 | `precheck_existing` | Counts the **requested** hashes classified as existing, each once, so the conservation identities of §4.2 hold even for a response that lists a hash twice or one that was not requested. For a conforming server it equals the previous figure; the summary line's format is unchanged |
| I6 | `Retry-After` | `busy` and `storage_unavailable` 60 s; `telemetry_unavailable` 600 s (configured cause) or 60 s (transient); `rate_limited` the time to the next token (in process) or to the end of the database-clock minute (database), at least 1 s. The crawler bounds every pause to [interval, 15 min] anyway |
| I7 | Telemetry store failure backoff | After a failed report transaction the store answers `telemetry_unavailable` (60 s) for 5 s, doubling up to 60 s, and resets on success. A lock timeout or deadline is that failed transaction's `503 storage_unavailable`. Readiness (schema up, telemetry privileges) is cached for 30 s |
| I8 | Database rate window | Counts accepted reports per minute of the **database clock** (`clock_timestamp()`), decoupled from the clamped receipt time, which keeps ordering the snapshot and keying the buckets. A report in any other minute than the window's, later or (after a backward clock step) earlier, starts a new window. A rate-limited report still advances `last_received_at` (it reached the transaction) and counts `reports_rate_limited`. Amended in review round 2 of #72: keyed on the receipt time, a backward step pinned every report into one receipt minute and refused the crawler until the clock caught up |
| I9 | Ranges | Rolling windows ending at `end`: hour 60 minute rows, day 1,440 minute rows, week 2,016 five-minute rows, month 720 hourly rows (30 days), year 8,760 hourly rows (365 days). `end` is an RFC 3339 UTC time aligned to the resolution; omitted, it is the end of the open bucket. Hour and day reach back 30 days, week 365 days, month and year to 2020-01-01 |
| I10 | Crawler process start | `uptime_ms` is measured from the reporter package's initialisation, before `main`. The final report is sent after `Pipeline.Stop` returns |
| I11 | A 1 Hz gauge with more samples than its interval allows | Sent as `null` instead of having the whole report refused (a scheduling anomaly; never observed) |
| I12 | `clock_skew_ms` | Clamped to ±2.6·10^12 before it is stored; the clamp is reachable only with a database clock after 2102 |
| I13 | Housekeeping and readiness | Housekeeping uses only its reserved connection and skips a pass while the last evaluated readiness says the schema is not up or a privilege is missing |
| I14 | Catalog digest of wide tables | `schemamig`'s test catalog joins the columns of a table wider than 99 columns in nested groups (a PostgreSQL function takes at most 100 arguments); narrower tables keep the previous form and digests |
| I15 | Liveness with mixed intervals | Each session is live by its own `G_s = max(5 × last_interval_s, 15 min)`, from the `telemetry_interval_s` of its last accepted report (`crawler_telemetry_session.last_interval_s`), for the live count and for the reactivation of an inactive session; the decision table keeps the incoming report's own `G` for its gap. Settled in review round 2 of #72: with the incoming report's `G`, a short-interval newcomer saw long-interval sessions as dead (a fifth live session) and a long-interval one saw dead short-interval sessions as live (a wrong refusal) |
| I16 | Report-time gauges | Exactly one sample: `n = 1` and `min = max = last = sum` (§3.1, §4); the previous check (`n = 1`, `sum = last`, `min ≤ last ≤ max`) accepted a report-time gauge with a range |
| I17 | Unreadable telemetry on the series route | `503` with a controlled Problem, or the cached series of the query marked stale; an empty `200` only for a successful read (§8.1). The statistics series route keeps its behaviour |
| I18 | Crawler page restructure (owner-approved 2026-11-30) | §8.2 and §8.3 replace the single column of the approved text (header, state, version, current values, charts) with the summary line and three views, and add the `session_started` note, the `alert` field of a series line, the markers, the problem badge and the pipeline table. The series route, its parameters, the chart groups and the data are unchanged: the overview's sparklines and the pipeline read the same route. Collapsed groups are remembered by `groups.js`, a guarded script of its own like the theme script; `admin.js` keeps no storage |
