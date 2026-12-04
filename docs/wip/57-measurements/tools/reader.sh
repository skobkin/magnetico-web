#!/usr/bin/env bash
# End-to-end timings of the fixed search shapes through persistence.Reader
# (#57), against a disposable database. Run from the repository root; logs no
# row contents. The word-pair sweep is budgets.sh.
#
#   usage: reader.sh <dsn> <out-file>
set -euo pipefail
MAGNETICO_MEASURE_SEARCH_DSN="$1" go test -run '^TestMeasureRealSearch$' -v -count=1 -timeout 60m ./persistence/ |
  grep -E '\||FAIL|^(---|ok)' | sed 's/.*_test\.go:[0-9]*: //' | tee "$2"
