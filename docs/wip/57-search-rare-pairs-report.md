# Report: search for words that rarely occur together (#57)

Status: implemented on `fix/0.9.0-hybrid-strict-search-f5`; awaiting the owner's review. The owner chose the 50 ms budget and approved web-v1 §6.2.7 (revision 13) on 2026-12-05.

## Problem

A name search sorted by date or size, for two common words that rarely occur together, took seconds. PostgreSQL expects many matches, walks `idx_torrents_discovered_on` (or `idx_torrents_total_size`) and filters row by row, so it reads the whole table. The same shape appears for one common word when the newest rows do not match it.

## Dataset and configuration

- A 10 % sample of a real 0.8.0 database, made by a private extraction tool: 3,460,097 torrents (ten ID windows; the newest rows are not included), table 444 MB, indexes 756 MB.
- A second copy of it with 3,000,000 newer synthetic rows that match none of the words: the "long run of recent non-matching rows" case.
- PostgreSQL 17.12 in a disposable container, data on local disk: `shared_buffers` 640 MB, `work_mem` 4 MB, `effective_cache_size` 5 GB, `random_page_cost` 4, `jit` on; `ANALYZE` run.
- All timings are warm. Behaviour at full size (ten times the rows) was **not measured**.

Only generic format words were searched; no row contents were logged. Word frequencies: [`raw/term-counts.txt`](57-measurements/raw/term-counts.txt).

## What was found before changing anything

1. **The slow case is real:** `mp4 flac` (501,604 and 48,237 matches, 20 together) took 1.9 s by date and 3.5 s by size.
2. **Speed depended on the connection's history.** pgx keeps statements prepared, and after five executions PostgreSQL may switch one to a generic plan. Confirmed with `pg_prepared_statements` (5 custom plans, then generic ones). The generic plan reads the trigram index and sorts: rare pairs become fast, but `1080p x264` goes from about 2 ms to 150 ms, and a rare single word from 1 ms to about 340 ms. So the same search could be fast or slow on different pool connections.

## Candidates

SQL prototypes ([`tools/candidates.sh`](57-measurements/tools/candidates.sh), [sample](57-measurements/raw/candidates-sample.md), [long run](57-measurements/raw/candidates-long-run.md)):

| Candidate | Rare pair | What else changes | Verdict |
|---|---|---|---|
| 1. Probe the trigram index for at most N rows, order them if they fit | about 6 ms | every common search pays the probe: 1080p 0.2 ms → 41–55 ms | rejected |
| 2. Force the generic plan | about 6 ms | `1080p x264` 2 ms → 145 ms; rare single word 1 ms → 340 ms | rejected |
| 3. Time-boxed ordered walk, then trigram index and sort | budget + about 8 ms | searches faster than the budget are unchanged | **chosen** |

No query-only candidate makes the long-run case fast for very common words: reading their hundreds of thousands of matches from the trigram index and sorting them takes about 165–230 ms by itself.

## What changed

`persistence/webread.go`, only for searches with at least one word sorted by date or size:

1. The search runs as before inside a savepoint, with `statement_timeout` set to the walk budget, 50 ms by default.
2. If its statement timeout cancels it, it runs again with `ORDER BY discovered_on + 0 …, id + 0 …` (or `total_size + 0`). No ordered index applies to those expressions, so the matches come from the trigram index. The rows, their order and keyset pagination are the same.
3. Both statements are sent unnamed (`pgx.QueryExecModeDescribeExec`), so they are always planned for the actual words. This costs one extra round trip to the database per statement. The one-round-trip mode (`QueryExecModeExec`) was tried first and dropped: it returns text results, which pgx cannot read when the server has `bytea_output = escape`.

A cancellation by someone else (`pg_cancel_backend`) has the same SQLSTATE 57014 as a statement timeout. Only the message tells them apart, and it is translated: by `lc_messages`, but also by a `LANGUAGE` variable in the server's environment, which wins over an `en_US.utf8` `lc_messages` (both checked on PostgreSQL 17). So each connection learns the message when it is established (`persistence.CalibrateSearchWalk`, a pgxpool `AfterConnect` hook): two statements run into a 1 ms timeout, and their message is kept with the connection if both agree. The search runs again only when the walk's error has that message. An unrecognised cancellation ends the search and does not start a new calibration. A connection that learnt nothing runs searches once, without a walk. With a walk budget of `0` the hook is not installed.

Two earlier forms were dropped after review. Retrying every 57014 restarted cancelled statements. Retrying when the budget had passed by the client's clock still restarted a statement cancelled late, because the server's timer starts when the statement arrives. Matching the English text alone made every slow word search fail on a translated server.

Calibration cost: median 2.7 ms, maximum 3.1 ms over 50 connections to a local container (warm, same host), 8 round trips and two `ERROR` log lines per new connection. Limits: a reload that changes `lc_messages` leaves open connections with a stale message, and their cut-off searches report a timeout until they are replaced; a failed calibration is visible only in the PostgreSQL log.

The budget is the setting `MAGNETICO_WEB_SEARCH_WALK_BUDGET` (`searchWalkBudget`, `--search-walk-budget`), added after a second review so that an operator can change it, or turn the second run off with `0`, without a new build. All measurements here use 50 ms unless they say otherwise. Not done here: counting the fallback (#110) and qualifying it under load at production size (#111).

A request without time left for the walk and a statement after it runs once. The sort by name, empty queries, info-hash lookups, the schema and the indexes are unchanged.

## Results

### Fixed shapes, end to end through `persistence.Reader` (ms, median of 3)

"Before" is the same query planned for its actual words and run once, which is what a fresh connection did.

| Shape | Sample before | Sample after | Long run before | Long run after |
|---|---|---|---|---|
| empty query, deep keyset pages | 0.3–0.5 | 0.4–0.5 | 0.4 | 0.3–0.4 |
| `1080p` by date | 0.6 | 0.8 | 958 | 274 |
| `1080p` by size | 1.0 | 1.1 | 1.0 | 1.6 |
| `1080p` by name (unchanged path) | 183 | 208 | 275 | 192 |
| `1080p` by date, deep keyset | 0.7 | 1.1 | 74 | **266** |
| `flac` by date | 2.2 | 2.4 | 67 | **123** |
| `dvdrip` by date | 5.3 | 6.8 | 75 | **142** |
| `ddp5` by date | 41 | 44 | 41 | 43 |
| `ubuntu` by date | 1.5 | 2.1 | 1.4 | 1.7 |
| `1080p x264` by date | 2.2 | 2.6 | 877 | 218 |
| `mp4 flac` by date | 1,850 | 58 | 6.9 | 7.3 |
| `mp4 flac` by size | 3,948 | 58 | 6.9 | 7.4 |
| `mp4 flac`, deep keyset | 1,043 | 59 | 7.2 | 7.9 |
| `mp4 flac 1080p` by date | 1,861 | 59 | 7.7 | 8.1 |
| `pdf 1080p` by date | 8.0 | 8.9 | 2,753 | 59 |
| `pdf 1080p` by size | 7.9 | 8.7 | 5,168 | 59 |
| `mp3 x265`, `epub 720p` | 4.4–5.2 | 4.9–5.8 | 4.4–5.1 | 4.9–5.7 |

Raw: [sample before](57-measurements/raw/reader-sample-no-fallback.txt), [after](57-measurements/raw/reader-sample.txt), [long run before](57-measurements/raw/reader-long-run-no-fallback.txt), [after](57-measurements/raw/reader-long-run.txt).

### 650 word searches, by walk budget

25 generic words, alone and in pairs, by date and by size. "Slower" counts searches that became more than 1.5× plus 10 ms slower than the same search run once.

| Sample | p90 | p99 | max | over 100 ms | slower |
|---|---|---|---|---|---|
| no fallback | 275 ms | 2.4 s | 3.9 s | 115 | – |
| **50 ms** | 64 ms | 161 ms | 241 ms | 25 | 15 |
| 100 ms | 109 ms | 210 ms | 268 ms | 115 | 8 |
| 150 ms | 157 ms | 185 ms | 238 ms | 115 | 0 |

| Long run | p90 | p99 | max | over 100 ms | slower |
|---|---|---|---|---|---|
| no fallback | 865 ms | 2.9 s | 5.7 s | 142 | – |
| **50 ms** | 118 ms | 272 ms | 359 ms | 87 | 25 |
| 100 ms | 147 ms | 326 ms | 421 ms | 143 | 9 |
| 150 ms | 185 ms | 368 ms | 482 ms | 141 | 0 |

The "no fallback" and 50 ms rows are measured with the final code. The 100 ms and 150 ms rows were measured before the change of statement mode (one round trip instead of two), which is far below the differences between budgets. Raw: `57-measurements/raw/sweep-*.txt`.

For comparison, master on a connection whose statements had switched to generic plans gave p90 65 ms, p99 211 ms and max 346 ms on the sample ([raw](57-measurements/raw/sweep-sample-named-statements.txt), "without fallback"), at the price described above: some fast searches become 150–340 ms and rare pairs are fast or slow depending on the connection.

## Acceptance criteria

The criteria approved with the plan could not all be met; the owner accepted the 50 ms trade-off.

| Criterion | Result |
|---|---|
| Rare pairs at most about 50 ms | 58–60 ms (budget plus the second statement); 7–9 ms where the first plan is already good |
| Long-run case at most about 50 ms | **Not met** for very common words: 220–275 ms, from 0.9 s (rare pairs behind the long run: met) |
| Other shapes no worse than 2× + 10 ms | Met on the sample for every fixed shape; 1 of 650 sweep searches is over it (55 → 137 ms). **Not met** in the long run for one fixed shape (the deep `1080p` keyset page: a 74 ms walk is cut at 50 ms and the search takes 266 ms) and 2 of 650 sweep searches (46 → 113 ms, 59 → 265 ms). `flac` and `dvdrip` there get slower too (67–75 → 123–142 ms) but stay inside the rule |

## Costs and limits

- A search that falls back spends the 50 ms walk for nothing, then does the second statement's work. So a search whose walk would have finished just after 50 ms now takes 50 ms plus the whole second statement: up to 4.5× here (59 → 265 ms), and for very common words at full size possibly tens of times (an estimate). A cold cache, slow storage or a loaded server may push walks that are fast when warm past 50 ms. Full size, cold storage and load were **not measured**.
- The second statement reads and sorts every match, so its cost grows with the number of matches. On a database ten times this size a very common word behind a long non-matching run would be correspondingly slower. This is **not measured**. `MAGNETICO_WEB_SEARCH_TIMEOUT` still bounds every search.
- `pg_trgm` finds no trigram in some words (`+++`, `c++`; with the `C` character type, also words in non-Latin scripts), so the trigram index cannot narrow them: the second statement reads every row, usually in a parallel sequential scan (web-v1 §6.2.7). Some such searches became slower, others faster. On 3,000,000 synthetic rows (2 parallel workers, warm), `+++` by date went from 63 ms to 427 ms and `c++` from 287 ms to 434 ms. Follow-up: #107.
- PostgreSQL logs each cut-off walk as an `ERROR` line (statement with placeholders only), and for a parallel plan also lines from its workers: [`web-deployment.md`](../web-deployment.md) §7.
- Word searches by date or size are described and planned on every execution (both well under 1 ms here, with the database on the same host). Together with the savepoint, even a search whose walk is enough makes four more round trips to the database than before: `SAVEPOINT`, `SET LOCAL statement_timeout`, the description and `ROLLBACK TO SAVEPOINT`. A database 5 ms away would add about 20 ms (counted from the code, not measured over a delayed link). Calibration adds its cost once per connection (above); the timings in this report were measured before it existed and do not include it.
- The sort by name is unchanged, including its cached statements.

## Tests

- `persistence/webread_search_fallback_test.go`: the fallback runs when the walk exceeds its budget, returns the right page, keeps `LIMIT n+1` and the bans, lowers the statement timeout to the time left; sorts by name, empty queries and requests without room for a second statement run once; the second form's plan uses the trigram index and no ordered index.
- Added after later reviews: a walk cancelled with `pg_cancel_backend` is not run again, also when the time measured by the caller has passed the budget, and also with translated messages; no calibration follows. `webread_search_calibration_test.go`: the message is learnt by a role without grants and the connection is left idle; the fallback works with translated messages; uncalibrated connections (no hook, disagreeing probes, `pg_sleep` revoked) search once. Translated messages are produced by rewriting the server's error responses in the test, so they need no server locale. The search tests were also run once against a server with `lc_messages = de_DE.UTF-8` and once against one with `LANGUAGE=de`.
- `persistence/webread_search_plan_cache_test.go`: date- and size-ordered word searches leave no prepared statement, and searches work with `bytea_output = escape`.
- The setting: `TestSearchWalkBudgetOption` (value, rounding, off), `TestWebSearchWalkBudget` (sources and validation) and `TestSearchWalkBudgetSettingReachesTheSearch` (the running service).
- `TestSearchKeysetWalksAllSortsAndDirections` also walks the second form; the timeout and cancellation tests also run with a search word.
- Seven mutations (second form on plain columns, no fallback, timeout not recomputed, no room check, room check ignoring the walk, text results, named statements) each failed a test.

## Reproducing

Against a disposable database only:

```sh
# plans, SQL level
COLD=0 docs/wip/57-measurements/tools/explain-sample.sh <container> <database> <out-dir>
# fixed shapes through the Reader; MAGNETICO_MEASURE_WALK_BUDGET=1h runs each search once
docs/wip/57-measurements/tools/reader.sh <dsn> <out-file>
# word-pair sweep per budget
docs/wip/57-measurements/tools/budgets.sh <dsn> <out-prefix> 50ms 100ms 150ms
```
