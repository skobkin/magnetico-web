#!/bin/bash
# Task 11 C3: one idle crawl run with telemetry on or off (see c3.txt). The fake
# ingest (c3-fake-ingest.py) answers 202 to everything. The recorded run used bc,
# which the host lacked, so its shutdown_s is empty; the shutdown bound is pinned
# by TestShutdownBoundWithAHangingEndpointAndLogPrivacy instead.
# usage: run.sh <bin> <disabled true|false> <seconds>
BIN=$1; DIS=$2; SECS=$3; PORT=18$((RANDOM%900+100))
python3 -I c3-fake-ingest.py $PORT & FP=$!
sleep 0.5
Q=$(mktemp -d)
env -i PATH=/usr/bin:/bin MAGNETICO_CRAWL_INGEST_URL=http://127.0.0.1:$PORT MAGNETICO_CRAWL_INGEST_TOKEN=mgc_0123456789abcdef0123456789abcdef0123456789a \
  MAGNETICO_CRAWL_QUEUE_DIR=$Q MAGNETICO_CRAWL_INDEXER_ADDR=127.0.0.1:0 MAGNETICO_CRAWL_BOOTSTRAP_NODE=127.0.0.1:1 \
  MAGNETICO_CRAWL_TELEMETRY_INTERVAL=15s MAGNETICO_CRAWL_TELEMETRY_DISABLED=$DIS MAGNETICO_CRAWL_LOG_LEVEL=warn \
  $BIN crawl > $Q.log 2>&1 & CP=$!
for i in $(seq 1 $SECS); do sleep 1; done
RSS=$(awk '/VmRSS/{print $2}' /proc/$CP/status); THR=$(awk '/Threads/{print $2}' /proc/$CP/status)
START=$(date +%s.%N); kill -TERM $CP; wait $CP; RC=$?; END=$(date +%s.%N)
kill -TERM $FP; wait $FP
echo "{\"telemetry_disabled\":$DIS,\"seconds\":$SECS,\"rss_kib\":$RSS,\"threads\":$THR,\"exit\":$RC,\"shutdown_s\":$(python3 -c "print(round($END - $START, 3))")}"
grep -c "telemetry" $Q.log | sed 's/^/telemetry log lines: /' >&2
rm -rf $Q $Q.log
