#!/usr/bin/env bash
# The word-pair sweep once per walk budget (#57), against a disposable database.
# Run from the repository root; logs no row contents. "without fallback" is the
# same search run once, with no budget.
#
#   usage: budgets.sh <dsn> <out-prefix> <budget>...
set -euo pipefail
dsn=$1 prefix=$2
shift 2
for budget in "$@"; do
  MAGNETICO_MEASURE_WALK_BUDGET="$budget" MAGNETICO_MEASURE_SEARCH_DSN="$dsn" \
    go test -run '^TestMeasureRealSearchSweep$' -v -count=1 -timeout 60m ./persistence/ |
    grep -E 'worse|fallback|FAIL' | sed 's/.*_test\.go:[0-9]*: //' >"$prefix-$budget.txt"
  echo "== $budget: $(grep -c '^worse:' "$prefix-$budget.txt" || true) worse"
  grep -v '^worse:' "$prefix-$budget.txt"
done
