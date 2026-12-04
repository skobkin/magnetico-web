# EXPLAIN (ANALYZE, BUFFERS, SETTINGS) summary (10 % sample)

- container: magnetico-57-pg, database: magnetico_sample, taken: 2026-12-04T20:09:37Z, cold restarts: 0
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
| 01-empty-newest | 0.116 | 0.100 | 0.096 | 0.096 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 02-empty-oldest | 0.103 | 0.100 | 0.108 | 0.112 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 03-empty-size-desc | 0.390 | 0.288 | 0.298 | 0.306 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 05-deep-keyset-newest | 0.099 | 0.104 | 0.103 | 0.093 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 06-deep-keyset-backward | 0.094 | 0.093 | 0.093 | 0.092 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 07-deep-keyset-size | 0.386 | 0.480 | 0.390 | 0.420 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 08-common-term-newest | 0.253 | 0.255 | 0.250 | 0.248 | 51 | Incremental Sort | Buffers: shared hit=21 |
| 09-common-two-terms-together | 1.830 | 1.824 | 1.877 | 1.849 | 51 | Incremental Sort | Buffers: shared hit=85 |
| 10-common-term-size | 2.659 | 2.691 | 2.702 | 2.745 | 51 | Incremental Sort | Buffers: shared hit=867 |
| 11-common-term-name | 203.466 | 202.947 | 198.923 | 200.016 | 51 | Sort | Buffers: shared hit=57046 |
| 12-mid-term | 1.619 | 1.654 | 1.677 | 1.617 | 51 | Incremental Sort | Buffers: shared hit=89 |
| 13-selective-term | 62.561 | 61.591 | 61.842 | 62.855 | 51 | Sort | Buffers: shared hit=20111 |
| 15-no-hit | 0.116 | 0.105 | 0.097 | 0.105 | 0 | Sort | Buffers: shared hit=16 |
| 16-cyrillic-term | 15.244 | 14.563 | 14.977 | 17.459 | 51 | Sort | Buffers: shared hit=3349 |
| 17-common-term-deep-keyset | 0.333 | 0.351 | 0.350 | 0.348 | 51 | Incremental Sort | Buffers: shared hit=22 |
| 18-infohash-lookup | 0.051 | 0.037 | 0.039 | 0.036 |  | Index Scan using torrents_info_hash_key on torrents | Buffers: shared hit=4 |
| 19-anchor-only-lookup | 0.058 | 0.072 | 0.063 | 0.050 |  | Index Scan using torrents_pkey on torrents | Buffers: shared hit=4 |
| 20-rss-max-offset | 1.337 | 1.207 | 1.244 | 1.206 | 1000 | Index Scan Backward using torrents_pkey on torrents | Buffers: shared hit=264 |
| 21-rare-pair-mp4-flac | 1864.687 | 1849.651 | 1870.479 | 1886.046 | 20 | Incremental Sort | Buffers: shared hit=99470 |
| 22-rare-pair-mp3-x265 | 4.482 | 4.239 | 4.680 | 4.129 | 7 | Sort | Buffers: shared hit=193 |
| 23-rare-pair-pdf-1080p | 8.098 | 7.981 | 7.936 | 8.215 | 11 | Sort | Buffers: shared hit=455 |
| 24-rare-pair-mp4-flac-size | 3613.274 | 3495.213 | 3705.818 | 3448.838 | 20 | Incremental Sort | Buffers: shared hit=3476475 |
| 25-rare-pair-epub-720p | 5.827 | 5.302 | 5.215 | 5.293 | 45 | Sort | Buffers: shared hit=284 |
| 26-old-format-term-newest | 4.846 | 5.055 | 5.073 | 5.008 | 51 | Incremental Sort | Buffers: shared hit=262 |
| 27-rare-single-term | 3.236 | 3.154 | 3.084 | 3.095 | 51 | Sort | Buffers: shared hit=535 |
| 28-rare-pair-pdf-1080p-size | 8.002 | 8.243 | 7.891 | 8.085 | 11 | Sort | Buffers: shared hit=455 |
| 29-rare-pair-mp4-flac-oldest | 1912.868 | 1887.549 | 1927.363 | 1885.772 | 20 | Incremental Sort | Buffers: shared hit=75361 |
| 30-common-two-terms-together-size | 14.844 | 14.453 | 14.927 | 14.473 | 51 | Incremental Sort | Buffers: shared hit=5290 |

## Generic-plan check (prepared two-term search)

Six executions with common patterns, then the rare pair; then the same with plan_cache_mode = force_generic_plan.
```
Time: 2.720 ms
Time: 2.339 ms
Time: 0.550 ms
Time: 1.166 ms
Time: 1.338 ms
Time: 102.796 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.566..6.568 rows=20 loops=1)
  Buffers: shared hit=141 read=108
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.566..6.566 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=141 read=108
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=6.486..6.559 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=141 read=108
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=6.474..6.475 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=107 read=108
Planning Time: 0.014 ms
Execution Time: 6.585 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.030..6.032 rows=20 loops=1)
  Buffers: shared hit=249
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.030..6.031 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=249
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=5.966..6.027 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=249
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=5.957..5.957 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=215
Planning:
  Buffers: shared hit=1
Planning Time: 0.070 ms
Execution Time: 6.039 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=3.826..3.827 rows=7 loops=1)
  Buffers: shared hit=187
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=3.826..3.826 rows=7 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 26kB
        Buffers: shared hit=187
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=3.811..3.824 rows=7 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Heap Blocks: exact=7
              Buffers: shared hit=187
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=3.806..3.806 rows=7 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=180
Planning Time: 0.004 ms
Execution Time: 3.842 ms
```
