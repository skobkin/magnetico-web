#!/usr/bin/env bash
# Prototype timings of the #57 candidates against a disposable database.
# Prints EXPLAIN ANALYZE execution times (ms, median of 3 after one warm-up) and
# no row contents.
#
#   usage: candidates.sh <container> <database>
set -euo pipefail
CT=$1; DB=$2
COLS="id, info_hash, name, total_size, discovered_on, file_count"
T="magneticod.torrents"
TRIGRAM="SET LOCAL enable_seqscan = off; SET LOCAL enable_indexscan = off; SET LOCAL enable_indexonlyscan = off;"

# ms <settings> <sql>: median execution time of 3 runs after one warm-up.
ms() {
  {
    echo "BEGIN READ ONLY; $1"
    for _ in 1 2 3 4; do echo "EXPLAIN (ANALYZE, TIMING OFF) $2;"; done
    echo "ROLLBACK;"
  } | docker exec -i "$CT" psql -U postgres -d "$DB" -X -q -A -t |
    sed -n 's/^Execution Time: \([0-9.]*\) ms/\1/p' | tail -3 | sort -g | sed -n 2p
}

where() { # words
  local w out=""
  for w in "$@"; do out+="${out:+ AND }name ILIKE '%$w%'"; done
  echo "$out"
}

echo "| words | order | today | 1a: probe cap 1000 | 1b: probe cap 10000 | trigram + sort (fallback of 3) | generic plan (2) |"
echo "|---|---|---|---|---|---|---|"
for words in "1080p" "dvdrip" "flac" "ubuntu" "ddp5" "1080p x264" "mp4 flac" "pdf 1080p" "mp3 x265" "mp4 flac 1080p"; do
  for col in discovered_on total_size; do
    # shellcheck disable=SC2086
    w=$(where $words)
    today=$(ms "" "SELECT $COLS FROM $T WHERE $w ORDER BY $col DESC, id DESC LIMIT 51")
    p1=$(ms "$TRIGRAM" "SELECT $COLS FROM $T WHERE $w LIMIT 1001")
    p2=$(ms "$TRIGRAM" "SELECT $COLS FROM $T WHERE $w LIMIT 10001")
    # +0 keeps the planner off the ordered index.
    tri=$(ms "" "SELECT $COLS FROM $T WHERE $w ORDER BY $col + 0 DESC, id + 0 DESC LIMIT 51")
    n=0 params="" args="" where_p=""
    for word in $words; do
      n=$((n + 1))
      params+="${params:+,}text"; args+="'%$word%',"; where_p+="${where_p:+ AND }name ILIKE \$$n"
    done
    gen=$({
      echo "SET plan_cache_mode = force_generic_plan;"
      echo "PREPARE g($params,bigint) AS SELECT $COLS FROM $T WHERE $where_p ORDER BY $col DESC, id DESC LIMIT \$$((n + 1));"
      for _ in 1 2 3 4; do echo "EXPLAIN (ANALYZE, TIMING OFF) EXECUTE g(${args}51);"; done
    } | docker exec -i "$CT" psql -U postgres -d "$DB" -X -q -A -t |
      sed -n 's/^Execution Time: \([0-9.]*\) ms/\1/p' | tail -3 | sort -g | sed -n 2p)
    echo "| $words | $col | $today | $p1 | $p2 | $tri | $gen |"
  done
done
