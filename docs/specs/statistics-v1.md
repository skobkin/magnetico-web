# Ingest statistics v1 — normative contract

Status: implemented in Task 09 (0.8.0, unreleased). This document is the contract between the ingest instrumentation (`internal/ingest/stats`), the schema `magnetico_stats` (`internal/opstats`) and the read model of the administrator section (`internal/web/admin/stats`). Operator guidance is in [`docs/operator-statistics.md`](../operator-statistics.md); the measured behaviour is in [`docs/wip/09-statistics-admin-report.md`](../wip/09-statistics-admin-report.md).

The statistics describe **operation**, not content. They never store a payload, an info hash, a torrent name, a file path, a credential, a token digest or a request body, and they never associate a crawler with a torrent.

## 1. Scope and non-goals

- Collected by the `ingest` service only, in memory, and persisted by one writer per process into the schema `magnetico_stats` of the **same PostgreSQL database**. No new infrastructure, no exposed metrics endpoint, no database connection from the crawler, no write per request or per processed torrent.
- Statistics failures never interrupt ingestion, change an admission decision, delay a response beyond the recorder's critical section, or affect authentication. `MAGNETICO_INGEST_STATS_DISABLED=true` turns the whole subsystem off (no writer, no connections).
- Out of scope in 0.8.0: crawler-side statistics, per-crawler time series, retention or deletion of old aggregates (hourly, daily and monthly rows are kept indefinitely), live updating, exporters.
- *Amendment (#72):* crawler telemetry — operational counters and gauges reported by each crawler, stored as per-crawler time series in six tables of the same schema — is covered by its own contract, [`crawler-telemetry-v1.md`](crawler-telemetry-v1.md). Its tables form a separate privilege group, its readiness is separate from the statistics' (§8), and the kill switch disables both.

## 2. Boundaries and conservation

All times are UTC. An event is attributed to the UTC **hour of its occurrence**, decided inside the recorder's critical section from the process clock: `hour = max(hourOf(now), lastHour)`; a short backward clock step never produces an older hour (the event stays in the latest hour and does not set the coverage minute of the hour the clock has left), a forward step leaves hours without a row (a missing observation), and a step of more than 26 hours either way sets `clock_anomaly`. Day and month are derived from the hour.

Byte counts are HTTP **request-body** bytes actually read (both endpoints, authenticated requests only); TLS, headers and responses are not counted.

Two boundaries exist for the processing of a record:

- the **creation boundary**: `torrents_created` is counted the moment `AddTorrent` reports that the torrent was created, whatever happens to the queue row afterwards;
- the **settlement boundary**: `settled_stored_new`, `settled_stored_existing` and `settled_quarantined` are counted **after** the queue row left the queue (deleted or moved to quarantine), and are mutually exclusive. "Existing" is what the settling attempt's `AddTorrent` reported, so it includes a torrent created by an earlier attempt whose queue-row delete failed.

**Conservation.**

1. At every instant, over every drained delta plus the live accumulator: `records_received − records_acknowledged − records_refused = in_flight`, where `in_flight` is the number of validated records whose admission has not finished. Every drained delta additionally satisfies `records_acknowledged = records_enqueued + admission_duplicates` exactly.
2. At **quiescence** — no handler running, for example after the graceful shutdown's final flush — `records_received = records_acknowledged + records_refused` exactly.
3. Event time is kept, so one bucket can show a residual of at most *concurrent requests × 256 records* (an admission that starts in hour H and ends in hour H+1 contributes `received` to H and its outcome to H+1). The residuals cancel in neighbouring buckets; no user interface presents the identity per bucket.
4. After a crash the records that were received but never acknowledged or refused stay as a permanent residual of that period (the crawler resends them, and the resend is a new `received` event). It is shown, not repaired.

Counters saturate at 2^62 in memory and in SQL.

## 3. Counters

Every counter is a monotone `bigint` per hour bucket (`agg_hour`, summed into `agg_day` and `agg_month`). A request rejected before authentication succeeded has no crawler and counts globally only.

*Amendment (#72, U12):* the authentication counters (`auth_cache_hits`, `auth_cache_misses`, `auth_db_lookups`, `auth_busy`, `auth_storage_failures`) include crawler telemetry requests, which share the authenticator. No other counter of this section counts a telemetry request: telemetry never changes the request, record, byte or rejection counters, and never updates `crawler_activity`.

| Counter | Recorded when | Definition |
|---|---|---|
| `submit_requests` | authentication succeeded (before the content type, the body or the queue is looked at) | HTTP submit requests, any outcome: a request rejected for its content type or refused busy is counted here too, so a rejected request never appears without the request it rejected |
| `submit_requests_validated` | the envelope decoded and every record validated | denominator of "records per request" |
| `records_received` | the same moment | records in validated requests, before admission |
| `records_enqueued` | `Admit` returned without error | rows inserted into the queue |
| `admission_duplicates` | the same | records that were already pending in the queue, or repeated within the same request |
| `records_acknowledged` | the same | `records_enqueued + admission_duplicates` |
| `records_refused` | `Admit` returned an error | records whose admission ended without an acknowledgement |
| `bytes_body` | the request body was read | request-body bytes of authenticated requests |
| `bytes_accepted` | the same as `records_enqueued` | payload bytes of inserted rows |
| `exists_requests` | authentication succeeded (the same moment as `submit_requests`) | requests **attempted**, any outcome |
| `exists_hashes` | the request decoded and every hash was valid, and the lookup ran | hashes **checked**, whatever became of the lookup; a request rejected before that point contributes none |
| `exists_found` | per hash | **classified**: already stored |
| `exists_missing` | per hash | **classified**: not stored |
| `exists_unknown` | per hash | **not classified**: the existence service could not decide, or the lookup failed, timed out or was cancelled. `exists_hashes = found + missing + unknown` for every request that ran; a hash is never silently omitted, and the cache hit and miss counts of a failed lookup are kept. (A request whose whole lookup failed is also counted in `rejected_storage_unavailable`; a cancelled one has no rejection class.) |
| `cache_hit_positive` | per checked hash | answered from the positive existence cache |
| `cache_hit_negative` | per checked hash | answered from the negative existence cache |
| `cache_miss` | per checked hash | looked up in PostgreSQL |
| `auth_cache_hits` | authentication | credential found in the 60 s cache |
| `auth_cache_misses` | authentication | any well-formed request the cache could not answer (absent or expired), including coalesced waiters and requests then refused busy; `auth_cache_hits + auth_cache_misses` is the number of well-formed credentials presented, and `auth_busy` is a subset of the misses |
| `auth_db_lookups` | authentication | queries actually executed |
| `auth_storage_failures` | authentication | lookups that failed (error, timeout) |
| `auth_busy` | authentication | requests refused because the bounded lookup state was full or a slot wait expired |
| `rejected_auth` | a 401 was written | requests refused as unauthorised |
| `rejected_unavailable_auth` | a 503 raised by the authenticator | storage failure or load shedding during authentication |
| `rejected_malformed` | a 405, 415 or malformed-request error was written | requests |
| `rejected_too_large` | `payload_too_large` or `record_too_large` | requests |
| `rejected_invalid_record` | `invalid_record` or `unsupported_version` | requests |
| `rejected_queue_full` | the queue quota refused the batch | requests |
| `rejected_storage_unavailable` | admission failed on a storage error | requests |
| `rejected_busy` | the endpoint's concurrency limit refused the request (`busy`) | requests |
| `rejected_internal` | any other server error | requests |
| `processing_attempts` | the consumer started an attempt | attempts |
| `processing_retries` | an attempt was rescheduled | retries |
| `processing_storage_errors` | the consumer backed off globally | storage errors |
| `torrents_created` | creation boundary | torrents created |
| `settled_stored_new` | settlement boundary | rows settled after a creation |
| `settled_stored_existing` | settlement boundary | rows settled although the torrent existed |
| `settled_quarantined` | settlement boundary | rows moved to quarantine |
| `processing_ms_sum` | settled-stored | claim-to-delete wall time, milliseconds |
| `processing_ms_count` | settled-stored | number of timed settlements |

The `rejected_*` counters count **requests**; their records are counted only where a decoded count exists (`records_refused`). The nine reject classes are fixed; a new class is a schema version bump.

## 4. Gauges and storage measures

Gauges describe the **one database**, not an instance; they are sampled by the elected instance only (§9) and **never summed across instances**. Each hour bucket stores `sum`, `n`, `min`, `max` and `last` per gauge, so a mean is `sum ÷ n` and nothing averages averages.

| Gauge | Meaning |
|---|---|
| `queue_rows` | rows in `magnetico_ingest.queue` |
| `queue_bytes` | payload bytes of the queue rows (no estimate exists; unavailable when the exact count cannot finish) |
| `quota_used_bytes` | `usage.used_bytes`: queue and quarantine bytes together, exact |
| `quarantine_rows` | rows in `magnetico_ingest.quarantine` |
| `quarantine_bytes` | payload bytes of the quarantine rows |
| `oldest_age_s` | age in seconds of the oldest queue row (`min(received_at)`; the lowest-`id` row when the scan times out, flagged approximate) |
| `quota_utilisation_ppm` | `quota_used_bytes` ÷ the quota **configured when the sample was taken**, in parts per million (128-bit arithmetic, saturating); not recorded for a sample taken with no quota configured. The ratio is stored per observation, so reconfiguring the quota never rewrites the meaning of history; a bucket's average is `sum ÷ n`, its peak is `max` |
| `queue_rows_approx` | 0 or 1 per sample: the queue row count is a planner estimate (the exact count did not finish in its budget); a bucket's `sum` is the number of estimated samples and `max` says whether any was |
| `quarantine_rows_approx` | the same for the quarantine row count (flagged separately: one count can be exact while the other is not) |
| `oldest_age_approx` | the same for the oldest age (lowest-`id` fallback) |

Storage is sampled every 5 minutes into `storage_hour`, `storage_day` and `storage_month` (`last`, `max`, `sum`, `n` per measure). The categories do not overlap and reconcile: measure 5 equals measures 1 + 2 + 3 + 4 exactly (a difference is flagged, not hidden).

**One sample, one breakdown.** The `last` values of a bucket are one bundle: they all come from the newest sample of that bucket, and a measure that sample could not read stays missing (`NULL`) instead of being filled from an older sample. Categories measured at different times are therefore never shown as one breakdown; the chart draws the stack of measures 1–4 only for a bucket whose newest sample has all four, and the totals of the same sample are still drawn. **Reconciliation has three outcomes, stored per sample:** *reconciled*, *mismatch* (all five measures were read and 1 + 2 + 3 + 4 ≠ 5 — a genuine inconsistency, `reconciliation_mismatches`) and *not evaluated* (a measure was unavailable, so the check could not run — not an inconsistency, `unevaluated_samples`). A mismatch is retried once; **the whole sample, retry included, shares one deadline of 20 s**, and a first read that did not reconcile is kept, flagged, when the retry does not finish in time (a half-finished retry is never used). The chart carries a per-bucket note for an approximate count, an incomplete breakdown, a mismatch and a check that was not evaluated.

| Storage measure | Definition |
|---|---|
| `torrents_table_bytes` | `pg_table_size('magneticod.torrents')` (heap, FSM, VM, TOAST relation and TOAST index; no ordinary index) |
| `blobs_table_bytes` | `pg_table_size('magneticod.torrent_file_blobs')`, the same composition |
| `indexes_bytes` | sum of `pg_indexes_size` over every table and materialised view in `magneticod` (all ordinary indexes) |
| `other_bytes` | sum of `pg_table_size` over every other table and materialised view in `magneticod`, plus every sequence; their ordinary indexes are in `indexes_bytes`, never here |
| `magneticod_total_bytes` | sum of `pg_total_relation_size` over the relation kinds `r`, `m` and `S` of the schema, by an independent expression |
| `ingest_total_bytes` | the same sum for `magnetico_ingest` |
| `database_total_bytes` | `pg_database_size(current_database())` |
| `indexed_torrents_estimate` | `n_live_tup`, else `reltuples`; always labelled approximate |

`bytes_per_torrent` is derived, never stored: `magneticod_total_bytes ÷ indexed_torrents_estimate` from the same sample, unavailable when the estimate is 0 or unknown; for a period it is the ratio of sums. WAL, backups, other databases and server disk are not counted.

## 5. Rates, windows, coverage and freshness

| Quantity | Formula | Unit |
|---|---|---|
| rolling rate, window W ∈ {60 s, 15 min, 60 min} | `Σ count_i(W) ÷ covered_i(W)` over fresh instances with `covered_i ≥ W/2` and a `window_end` within 30 s of the newest; excluded instances are listed | per second / minute / hour |
| completed calendar bucket | the stored count (never a rate) | per hour / day / month |
| average over a completed bucket | `count ÷ (covered_minutes × 60)`, only when `covered_minutes > 0`, flagged "partial" below the full length | per second |
| current (open) hour | count so far, labelled partial | count |
| weighted mean | `Σ sum ÷ Σ count` of stored pairs | per metric |

The rolling-rate metrics (`opstats.WindowMetrics`, the one definition behind the in-memory ring, the heartbeat columns and the dashboard) are: `records_received`, `records_enqueued`, `records_acknowledged`, `settled`, `torrents_created`, `submit_requests`, `exists_requests`, `exists_hashes`, `bytes_body`, `auth_cache_hits`, `auth_cache_misses`, `auth_db_lookups`, `auth_busy` and `auth_storage_failures`; the authentication cache hit rate of a window is hits ÷ (hits + misses) of that window (a ratio of sums).

Rolling windows come from an in-memory ring of 3,600 one-second slots (the 60 s, 15 min and 60 min windows are sums over it) and use only completed seconds. **Coverage** is the set of UTC minutes in which a process was running and recording: `agg_hour.covered_mask` holds it as a bitmask merged with bitwise OR, so two instances in the same minute count once and coverage never exceeds the bucket length; day and month rows count the newly covered minutes (`covered_minutes`). A bucket with no row is a **missing observation**; a row with `covered_minutes > 0` and zero counters is a **measured zero**.

Three independent freshness clocks decide what the web shows: instances (`snapshot.published_at`: up under 30 s, stale under 5 min, else unavailable), queue state (`shared_state.queue_sampled_at`: fresh within 90 s, stale within 15 min, else unavailable) and storage (`storage_sampled_at`: fresh within 15 min, stale within 1 h, else unavailable). A failed queue sample leaves the instance "up" with the queue fields shown unavailable and their age. Nothing unavailable is rendered as zero.

## 6. Schema `magnetico_stats` version 1

Created by `magnetico migrate stats-schema-init` (idempotent, advisory lock, requires an up-to-date `magneticod`, fail closed, never repaired or downgraded). *Amendment (#73, D9):* the schema is upgraded only by its versioned schema migrations (`internal/opstats/migrations`, history in `magnetico_stats.schema_migrations`), which ingest applies at startup when the schema exists (a failure disables statistics and ingestion continues); an existing 0.8.0-rc2 schema is adopted once after an exact structural verification. `ingest` and `web` start without it; while its migrations are pending, ingest keeps statistics disabled and the web pages say *pending*. The statistics columns are fixed-width numerics and timestamps: **no `bytea`, no `text`, no JSON, no label, no foreign key** (the only `inet` is the last client address of a crawler). The one exception is the migration bookkeeping table `schema_migrations` that every 0.8.0 schema has: migration identifiers, source-file checksums and release versions, never statistics; its columns are pinned by a test. *Amendment (#72):* the five grammar-checked `build_*` `text` columns of `crawler_telemetry_latest` are the second pinned exception (§10).

| Table | Key | Content |
|---|---|---|
| `stats_version` | `version` | exactly one row, `1` |
| `ingest_instances` | `instance_id` | `started_at`, `last_flush_seq`, `last_flush_at`, `heartbeat_at`: the arbiter of the flush protocol |
| `snapshot` | `instance_id` | per-instance heartbeat state, updated in place every 10 s: cumulative totals, completed-slot window counts with `covered_s`, in-flight records, flush health counters; pruned after 24 h |
| `shared_state` | `id = 1` | the shared database state: latest gauges, `queue_sampled_at`, storage measures, `storage_sampled_at`, slot markers, approximation flags |
| `crawler_activity` | `crawler_id` | per registered crawler that ever connected: `first_seen_at`, `last_seen_at`, `last_ip`, `last_submit_at`, cumulative records, bytes and requests; bounded by the registry, never by traffic |
| `agg_hour`, `agg_day`, `agg_month` | `bucket_start` | the counters of §3, the gauge columns of §4, coverage |
| `storage_hour`, `storage_day`, `storage_month` | `bucket_start` | the storage measures of §4 |
| `crawler_telemetry_minute`, `crawler_telemetry_5min`, `crawler_telemetry_hour` | `crawler_id`, `bucket_start` | *Amendment (#72):* crawler telemetry time series, specified by `crawler-telemetry-v1.md` §6 |
| `crawler_telemetry_state` | `crawler_id` | crawler telemetry: the per-crawler lock row, rate window and receipt diagnostics |
| `crawler_telemetry_session` | `crawler_id`, `session_id` | crawler telemetry: the deduplication state, at most 64 rows per crawler |
| `crawler_telemetry_latest` | `crawler_id` | crawler telemetry: the latest snapshot (version, configuration, gauges) |

`CHECK` constraints keep `bucket_start` aligned to its unit in UTC, counters non-negative and `min ≤ max`, so the database refuses a row that violates them; the reader does not re-validate rows.

Crawler-activity merge: counters add; `first_seen_at` is `LEAST`; the pair (`last_seen_at`, `last_ip`) is replaced together only by a strictly newer `last_seen_at`; `last_submit_at` is `GREATEST` on its own, `NULL` ignored, so a delayed batch never moves a newer value back and an existence-only batch never erases a submission time.

Growth is measured, not assumed (§11 of the report): about 7.7 MiB per year of aggregates, linear.

## 7. Collection intervals and the flush protocol

| Activity | Interval | Connection |
|---|---|---|
| queue sample (elected instance) | 10 s (doubles up to 60 s when a cycle exceeds 2 s) | sampler |
| heartbeat (`snapshot` upsert) | 10 s, the first one as soon as the writer is ready | heartbeat |
| aggregate flush | 60 s, plus a drain on shutdown | flush |
| storage sample (elected instance) | 5 min | sampler |
| housekeeping (prune) | at most every 10 min, after a successful flush | flush |

The process owns three one-connection pools. A stalled flush shares no connection, goroutine or lock with the heartbeat, which reports `flush_stalled_s`.

**Sealed immutable batches.** The writer drains the recorder into a carry delta and seals it as a batch `(prev, seq)`; a sealed batch is never changed after its first attempt, newer events wait in the carry. One transaction per attempt starts with `UPDATE ingest_instances SET last_flush_seq = seq WHERE instance_id = id AND last_flush_seq = prev`; its affected-row count is the **single arbiter**: one row ⇒ apply the hour, day, month and per-crawler upserts and commit; zero rows ⇒ apply nothing and read the sequence (`seq` ⇒ it already committed, `prev` ⇒ a concurrent transaction rolled back, anything else ⇒ drop the batch, count `sequence_anomalies`, never reuse a number). A lost connection around `COMMIT` is therefore resolved by the next attempt without a double count. A batch older than 24 h is **abandoned as a tombstone** that keeps its sequence number and is resolved by the same arbiter, so there is no gap and no double count; buffered hours older than 26 hours are dropped and counted. Hour, day and month rows are locked in ascending order (`shared_state`, hours, days, months, crawlers).

A graceful shutdown makes a **final flush** bounded by 5 s, plus at most 2 s to close the statistics connections (the shutdown budget of `crawler-ingest-delivery-v1.md` §8 grows from 28 s to 35 s), that drains the sealed batch and the carry behind it. Counters lost on `SIGKILL` are bounded by the flush interval **only while persistence succeeds**; during a statistics-database outage up to 24 h of buffered hours are lost on a crash, and anything beyond the bound is dropped and counted.

**Retry cadence and recovery.** The flush runs on a 60 s tick. After a failed attempt the pause before the next one is 5 s, 10 s, then 15 s at most (a quarter of the flush interval): an attempt has its own 30 s deadline and the pause counts from its end, so the next tick is never skipped (before Task 09A the pause went up to a minute and every second tick was skipped under a sustained failure). The first successful attempt applies the sealed batch and then, in the same flush, whatever piled up behind it (sealed as the next batch only after the sealed one is resolved; at most four batches per flush), so a recovered database is caught up by the first successful tick instead of one batch per tick. Measured with the statistics tables locked for five minutes while 200 records/s were admitted: admission was unaffected throughout (`docs/wip/09A-pre-rc-qualification-report.md`, section 8).

## 8. Failure behaviour

| Event | Behaviour |
|---|---|
| statistics schema missing, invalid, unwritable or locked, or the kill switch | one warning; the writer backs off or is disabled; authentication and ingestion are unaffected; the dashboard says so |
| ingest schema missing or incompatible, seen by `ingest` or `ingest crawler` | refuses with the missing structure and the documented reinitialisation; never repaired |
| the same condition, seen by `web` | `web` starts; only the crawlers and quarantine pages say what is wrong |
| PostgreSQL unavailable | admission and authentication of uncached credentials answer 503; cached credentials keep authenticating until their 60 s end; accumulators keep counting in fixed memory (≤ 26 hours); heartbeats stop and the web shows stale, then unavailable |
| authentication storage failure | `503 storage_unavailable`, counted in `auth_storage_failures`; never a 401 |
| ingest restart | counters restart under a new `instance_id`; persisted aggregates continue |
| ambiguous commit | never double-counted; dropped only when unresolvable, and then counted |

*Amendment (#72):* inside an up schema, ingest evaluates two independent readiness states. The statistics are ready when the kill switch is off and the ingest role has every privilege of the statistics tables; crawler telemetry is ready when the kill switch is off, the role has every privilege of the six telemetry tables and the telemetry store is not backing off after a failure. A missing telemetry privilege or a failing telemetry write disables only telemetry, and the reverse; the web service likewise shows the telemetry status separately from the dashboard's. When the schema is not up (absent, pending, or from a newer release), the whole schema is not up and both are disabled, as #73 specifies.

A repeated failure is logged once per state, where the state is the SQLSTATE class of the error, not the driver's wrapper type; a log line never carries a driver error's text (host, user, database), only the class, or our own schema and privilege messages.

**Known telemetry limitations (stated, not hidden; an exact figure would need a change to the durable ingestion protocol).** (1) Counters are operational telemetry: a crash loses up to one flush interval, and the records received but not yet acknowledged at that moment stay as a permanent residual of the period. (2) A cancelled existence request counts its hashes as unknown but has no rejection class, and a client that gave up cannot be told apart from a slow one; a request refused before its body decodes counts no hashes. (3) `admission_duplicates` counts duplicates repeated within one request as well as records already pending; the protocol does not say which. (4) "Stored existing" includes torrents created by an earlier attempt of the same row (see §2). (5) A quota utilisation exists only for samples taken while a quota was configured. (6) An approximate count is flagged per sample and per bucket, but which individual row counts were estimated within a bucket is not kept.

**Clock excursions.** The process clock decides the hour of an event and the slot of a shared sample. A shared sample more than 6 slots (a minute; 2 storage slots) ahead of the writer's clock at flush time is **not applied** (counted in `gauge_batches_skipped_overlap`), and a stored slot marker that far ahead — written by a clock that was wrong — gives way to the next sample that agrees with the writer's clock, so one bad reading cannot freeze the queue and storage figures. The web service shows a source more than 30 s in the future as **unavailable**. In memory, an event hour is clamped so it never goes backwards, but the clamp does not pin: if the clock stays behind the latest hour used for five minutes, that hour is considered the wrong one (a forward excursion of the host clock), the clamp re-anchors to the clock and `clock_anomaly` is set; events of the first five minutes, and the excursion itself, stay in the future hour they were attributed to (a clock set back by more than 26 h also sets `clock_anomaly` at once). A random walk of forward and backward steps cannot leave the shared markers pinned: once the clock runs steadily the next samples are applied (`TestRepeatedClockAdjustmentsCannotPinTheSharedMarkers`). The crawler-activity timestamps and `first_seen_at` follow the same clock.

## 9. Multi-instance behaviour

Per-instance data (events, windows, cache, consumer statistics) is **summed** across instances. Shared data (queue, quota, quarantine, oldest age, storage) describes the one database and is **never summed**: only the instance whose queue consumer owns the advisory lock samples it, and a sample set is applied only if its first slot (`unix_seconds ÷ 10` for the queue, `÷ 300` for storage) is greater than the stored marker, so two instances can never contribute the same period; a handover race skips the shared-gauge part of one batch (counted in `gauge_batches_skipped_overlap`, at most about a minute of samples) while its event counters are applied regardless.

## 10. Privacy rules

1. No `bytea` or `text` column exists in the statistics tables of `magnetico_stats` (the migration bookkeeping table `schema_migrations` is the one pinned exception: identifiers, source-file checksums and versions only); no column holds a payload, info hash, name, path, credential or digest. *Amendment (#72, U1):* the second pinned exception is the five grammar-checked `build_*` `text` columns of `crawler_telemetry_latest` (version, commit, Go version, OS and architecture of a crawler, each with a `CHECK` on its grammar; [`crawler-telemetry-v1.md`](crawler-telemetry-v1.md) §4.9, §6.5).
2. A crawler is identified by its UUID; its `crawler_activity` row holds counts, byte totals, one address and timestamps, never a reference to a torrent.
3. Only the last client address per crawler is stored, resolved by the right-most-untrusted rule of `MAGNETICO_INGEST_TRUSTED_PROXIES` (the TCP peer when none is configured), never a raw header.
4. The administrator pages show crawler names, never tokens or digests; invitation codes and quarantine payloads and hashes are never shown (§ web-v1.md).

## 11. Qualification

The acceptance criteria that bound the cost of all of the above (instrumentation overhead, memory, write frequency, queue sampling, authentication, delivery batching, sabotage, delayed flushes, outage) were fixed before any measurement in the plan (`docs/wip/09-statistics-admin-plan.md`, "Acceptance criteria") and are answered one by one in the report.
