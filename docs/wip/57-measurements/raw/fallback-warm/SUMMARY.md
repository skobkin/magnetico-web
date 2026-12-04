# EXPLAIN (ANALYZE, BUFFERS, SETTINGS) summary (10 % sample)

- container: magnetico-57-pg, database: magnetico_sample, taken: 2026-12-04T21:46:27Z, cold restarts: 0
- server: PostgreSQL 17.12 (Debian 17.12-1.pgdg13+1) on x86_64-pc-linux-gnu, compiled by gcc (Debian 14.2.0-19) 14.2.0, 64-bit
- effective_cache_size = 6553608kB
- jit = on
- max_parallel_workers_per_gather = 2
- plan_cache_mode = auto
- random_page_cost = 4
- shared_buffers = 819208kB
- work_mem = 4096kB
- torrents rows (estimate) 3460986, table 444 MB, indexes 756 MB

| shape | first (ms) | warm 1 | warm 2 | warm 3 | rows | top plan node (last warm) | buffers (last warm) |
|---|---|---|---|---|---|---|---|
| 01-empty-newest | 0.110 | 0.098 | 0.102 | 0.107 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 02-empty-oldest | 0.151 | 0.154 | 0.157 | 0.177 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 03-empty-size-desc | 0.358 | 0.369 | 0.399 | 0.359 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 05-deep-keyset-newest | 0.117 | 0.101 | 0.096 | 0.106 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 06-deep-keyset-backward | 0.092 | 0.160 | 0.099 | 0.142 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 07-deep-keyset-size | 0.471 | 0.552 | 0.497 | 0.438 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 08-common-term-newest | 0.345 | 0.354 | 0.303 | 0.297 | 51 | Incremental Sort | Buffers: shared hit=21 |
| 09-common-two-terms-together | 2.036 | 2.007 | 1.953 | 2.023 | 51 | Incremental Sort | Buffers: shared hit=85 |
| 10-common-term-size | 3.244 | 3.508 | 3.248 | 3.351 | 51 | Incremental Sort | Buffers: shared hit=867 |
| 11-common-term-name | 218.742 | 215.400 | 209.891 | 210.745 | 51 | Sort | Buffers: shared hit=57046 |
| 12-mid-term | 1.804 | 1.783 | 1.769 | 1.765 | 51 | Incremental Sort | Buffers: shared hit=89 |
| 13-selective-term | 67.792 | 73.043 | 67.492 | 66.947 | 51 | Sort | Buffers: shared hit=20111 |
| 15-no-hit | 0.137 | 0.104 | 0.102 | 0.103 | 0 | Sort | Buffers: shared hit=16 |
| 16-cyrillic-term | 14.808 | 15.630 | 14.445 | 15.038 | 51 | Sort | Buffers: shared hit=3349 |
| 17-common-term-deep-keyset | 0.360 | 0.346 | 0.366 | 0.327 | 51 | Incremental Sort | Buffers: shared hit=22 |
| 18-infohash-lookup | 0.652 | 0.052 | 0.046 | 0.059 |  | Index Scan using torrents_info_hash_key on torrents | Buffers: shared hit=4 |
| 19-anchor-only-lookup | 0.066 | 0.055 | 0.072 | 0.056 |  | Index Scan using torrents_pkey on torrents | Buffers: shared hit=4 |
| 20-rss-max-offset | 1.604 | 1.517 | 1.516 | 1.900 | 1000 | Index Scan Backward using torrents_pkey on torrents | Buffers: shared hit=264 |
| 21-rare-pair-mp4-flac | 2031.504 | 1974.367 | 1965.827 | 1971.757 | 20 | Incremental Sort | Buffers: shared hit=99470 |
| 22-rare-pair-mp3-x265 | 4.588 | 4.314 | 4.519 | 4.421 | 7 | Sort | Buffers: shared hit=193 |
| 23-rare-pair-pdf-1080p | 8.763 | 8.488 | 9.106 | 8.723 | 11 | Sort | Buffers: shared hit=455 |
| 24-rare-pair-mp4-flac-size | 3930.266 | 4004.371 | 4177.824 | 4197.946 | 20 | Incremental Sort | Buffers: shared hit=3476475 |
| 25-rare-pair-epub-720p | 6.523 | 5.775 | 6.250 | 5.840 | 45 | Sort | Buffers: shared hit=284 |
| 26-old-format-term-newest | 5.544 | 5.456 | 5.815 | 5.564 | 51 | Incremental Sort | Buffers: shared hit=262 |
| 27-rare-single-term | 3.347 | 3.283 | 3.833 | 3.361 | 51 | Sort | Buffers: shared hit=535 |
| 28-rare-pair-pdf-1080p-size | 8.998 | 9.488 | 9.318 | 9.252 | 11 | Sort | Buffers: shared hit=455 |
| 29-rare-pair-mp4-flac-oldest | 2005.542 | 1985.957 | 1990.366 | 1998.685 | 20 | Incremental Sort | Buffers: shared hit=75361 |
| 30-common-two-terms-together-size | 15.247 | 13.943 | 15.466 | 14.112 | 51 | Incremental Sort | Buffers: shared hit=5290 |
| 31-fallback-rare-pair | 7.837 | 6.990 | 7.174 | 7.200 | 20 | Sort | Buffers: shared hit=255 |
| 32-fallback-rare-pair-size | 7.215 | 7.233 | 7.851 | 7.468 | 20 | Sort | Buffers: shared hit=255 |
| 33-fallback-common-term-keyset | 251.023 | 208.579 | 221.051 | 217.173 | 51 | Sort | Buffers: shared hit=57044 |

## Generic-plan check (prepared two-term search)

Six executions with common patterns, then the rare pair; then the same with plan_cache_mode = force_generic_plan.
```
Time: 2.902 ms
Time: 2.527 ms
Time: 0.584 ms
Time: 1.232 ms
Time: 1.288 ms
Time: 111.971 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.394..6.397 rows=20 loops=1)
  Buffers: shared hit=249
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.393..6.395 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=249
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=6.282..6.383 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=249
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=6.254..6.255 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=215
Planning Time: 0.015 ms
Execution Time: 6.419 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.517..6.522 rows=20 loops=1)
  Buffers: shared hit=249
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.516..6.519 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=249
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=6.392..6.507 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=249
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=6.367..6.368 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=215
Planning:
  Buffers: shared hit=1
Planning Time: 0.088 ms
Execution Time: 6.542 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=4.056..4.059 rows=7 loops=1)
  Buffers: shared hit=187
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=4.055..4.056 rows=7 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 26kB
        Buffers: shared hit=187
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=4.027..4.048 rows=7 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Heap Blocks: exact=7
              Buffers: shared hit=187
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=4.013..4.013 rows=7 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=180
Planning Time: 0.024 ms
Execution Time: 4.079 ms
```
