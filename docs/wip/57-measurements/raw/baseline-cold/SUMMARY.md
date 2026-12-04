# EXPLAIN (ANALYZE, BUFFERS, SETTINGS) summary (10 % sample)

- container: magnetico-57-pg, database: magnetico_sample, taken: 2026-12-04T20:10:23Z, cold restarts: 1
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
| 01-empty-newest | 0.123 | 0.067 | 0.067 | 0.067 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 02-empty-oldest | 0.128 | 0.075 | 0.079 | 0.129 | 51 | Incremental Sort | Buffers: shared hit=15 |
| 03-empty-size-desc | 0.414 | 0.116 | 0.106 | 0.108 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 05-deep-keyset-newest | 0.096 | 0.071 | 0.070 | 0.067 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 06-deep-keyset-backward | 0.110 | 0.075 | 0.069 | 0.063 | 51 | Incremental Sort | Buffers: shared hit=14 |
| 07-deep-keyset-size | 0.417 | 0.108 | 0.074 | 0.112 | 51 | Incremental Sort | Buffers: shared hit=65 |
| 08-common-term-newest | 0.290 | 0.232 | 0.253 | 0.226 | 51 | Incremental Sort | Buffers: shared hit=21 |
| 09-common-two-terms-together | 2.130 | 1.796 | 1.790 | 1.787 | 51 | Incremental Sort | Buffers: shared hit=85 |
| 10-common-term-size | 5.785 | 1.164 | 1.193 | 1.212 | 51 | Incremental Sort | Buffers: shared hit=867 |
| 11-common-term-name | 275.493 | 196.431 | 195.310 | 192.876 | 51 | Sort | Buffers: shared hit=57046 |
| 12-mid-term | 2.118 | 1.658 | 1.631 | 1.644 | 51 | Incremental Sort | Buffers: shared hit=89 |
| 13-selective-term | 161.986 | 46.359 | 46.023 | 47.147 | 51 | Sort | Buffers: shared hit=20111 |
| 15-no-hit | 0.125 | 0.088 | 0.085 | 0.082 | 0 | Sort | Buffers: shared hit=16 |
| 16-cyrillic-term | 25.195 | 6.738 | 6.377 | 6.303 | 51 | Sort | Buffers: shared hit=3349 |
| 17-common-term-deep-keyset | 0.346 | 0.298 | 0.280 | 0.266 | 51 | Incremental Sort | Buffers: shared hit=22 |
| 18-infohash-lookup | 0.043 | 0.022 | 0.023 | 0.022 |  | Index Scan using torrents_info_hash_key on torrents | Buffers: shared hit=4 |
| 19-anchor-only-lookup | 0.056 | 0.023 | 0.021 | 0.028 |  | Index Scan using torrents_pkey on torrents | Buffers: shared hit=4 |
| 20-rss-max-offset | 2.124 | 1.145 | 1.085 | 1.092 | 1000 | Index Scan Backward using torrents_pkey on torrents | Buffers: shared hit=264 |
| 21-rare-pair-mp4-flac | 2229.743 | 1912.953 | 1833.445 | 1837.113 | 20 | Incremental Sort | Buffers: shared hit=99470 |
| 22-rare-pair-mp3-x265 | 4.655 | 4.277 | 4.066 | 3.985 | 7 | Sort | Buffers: shared hit=193 |
| 23-rare-pair-pdf-1080p | 9.305 | 7.771 | 7.798 | 7.874 | 11 | Sort | Buffers: shared hit=455 |
| 24-rare-pair-mp4-flac-size | 3743.323 | 3438.894 | 3500.279 | 3478.474 | 20 | Incremental Sort | Buffers: shared hit=3476475 |
| 25-rare-pair-epub-720p | 6.186 | 4.878 | 5.269 | 4.972 | 45 | Sort | Buffers: shared hit=284 |
| 26-old-format-term-newest | 5.855 | 4.927 | 5.490 | 5.075 | 51 | Incremental Sort | Buffers: shared hit=262 |
| 27-rare-single-term | 4.668 | 1.511 | 1.515 | 1.487 | 51 | Sort | Buffers: shared hit=535 |
| 28-rare-pair-pdf-1080p-size | 8.941 | 7.842 | 7.874 | 7.738 | 11 | Sort | Buffers: shared hit=455 |
| 29-rare-pair-mp4-flac-oldest | 2147.580 | 1925.910 | 1886.521 | 1900.095 | 20 | Incremental Sort | Buffers: shared hit=75361 |
| 30-common-two-terms-together-size | 33.970 | 7.630 | 7.343 | 7.242 | 51 | Incremental Sort | Buffers: shared hit=5290 |

## Generic-plan check (prepared two-term search)

Six executions with common patterns, then the rare pair; then the same with plan_cache_mode = force_generic_plan.
```
Time: 2.929 ms
Time: 2.650 ms
Time: 0.562 ms
Time: 1.147 ms
Time: 1.416 ms
Time: 226.122 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.779..6.780 rows=20 loops=1)
  Buffers: shared hit=120 read=129
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.778..6.779 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=120 read=129
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=6.586..6.769 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=120 read=129
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=6.568..6.568 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=103 read=112
Planning Time: 0.030 ms
Execution Time: 6.797 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=6.091..6.093 rows=20 loops=1)
  Buffers: shared hit=249
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=6.091..6.092 rows=20 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 29kB
        Buffers: shared hit=249
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=6.027..6.088 rows=20 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Rows Removed by Index Recheck: 14
              Heap Blocks: exact=34
              Buffers: shared hit=249
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=6.018..6.018 rows=34 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=215
Planning:
  Buffers: shared hit=1
Planning Time: 0.072 ms
Execution Time: 6.100 ms
Limit  (cost=380.95..380.97 rows=9 width=97) (actual time=4.707..4.708 rows=7 loops=1)
  Buffers: shared hit=93 read=94
  ->  Sort  (cost=380.95..381.16 rows=87 width=97) (actual time=4.706..4.707 rows=7 loops=1)
        Sort Key: discovered_on DESC, id DESC
        Sort Method: quicksort  Memory: 26kB
        Buffers: shared hit=93 read=94
        ->  Bitmap Heap Scan on torrents  (cost=39.05..378.14 rows=87 width=97) (actual time=4.672..4.704 rows=7 loops=1)
              Recheck Cond: ((name ~~* $1) AND (name ~~* $2))
              Heap Blocks: exact=7
              Buffers: shared hit=93 read=94
              ->  Bitmap Index Scan on idx_torrents_name_gin_trgm  (cost=0.00..39.03 rows=87 width=0) (actual time=4.664..4.665 rows=7 loops=1)
                    Index Cond: ((name ~~* $1) AND (name ~~* $2))
                    Buffers: shared hit=89 read=91
Planning Time: 0.005 ms
Execution Time: 4.715 ms
```
