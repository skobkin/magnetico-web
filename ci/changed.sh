#!/bin/sh
# Usage: sh ci/changed.sh RULE
#
# Prints "run" or "skip": whether a check of ci.yaml has anything to check in this
# pipeline. Only a pull request can skip; every other event (push to master, tags, manual
# runs, cron) always prints "run", so a release never has a fast path and a wrong skip on a
# pull request is still caught on master after the merge.
#
# The changed files are the list merge-target writes for a pull request
# (CI_CHANGED_FILES, default .git/ci-changed-files: the merged state against the target
# branch). Fail-safe: no list, an empty list, a change to the workflow or to the skip tools
# themselves, or an unknown RULE print "run".
#
# Rules: a check is skipped only when no changed file can affect it.
#   go           fmt, lint, vet, build: everything outside docs/ (no Go package lives there,
#                and go:embed cannot reach it).
#   govulncheck  only Go code and the module files.
#   native       the archives: everything except docs/, test files, and the test-only
#                packages and files (end-to-end tests, repository checks, the JS self-tests).
set -u

rule=${1:-}
list=${CI_CHANGED_FILES:-.git/ci-changed-files}

[ "${CI_PIPELINE_EVENT:-}" = pull_request ] || { echo run; exit 0; }
[ -s "$list" ] || { echo run; exit 0; }

# mode "outside": run when a changed file matches none of the patterns.
# mode "touches": run when a changed file matches one of them.
case $rule in
go) mode=outside; set -- 'docs/*' ;;
govulncheck) mode=touches; set -- '*.go' 'go.mod' 'go.sum' ;;
native) mode=outside; set -- 'docs/*' '*_test.go' 'internal/e2e/*' 'internal/repocheck/*' 'internal/web/ui/jstest/*' ;;
*) echo run; exit 0 ;;
esac

while IFS= read -r f || [ -n "$f" ]; do
	[ -n "$f" ] || continue
	case $f in
	.woodpecker/* | ci/changed.sh | ci/affected/* | ci/test-readers.txt) echo run; exit 0 ;;
	esac
	hit=no
	for p in "$@"; do
		# shellcheck disable=SC2254 # the patterns are globs on purpose
		case $f in $p) hit=yes; break ;; esac
	done
	if [ "$mode" = outside ] && [ $hit = no ]; then echo run; exit 0; fi
	if [ "$mode" = touches ] && [ $hit = yes ]; then echo run; exit 0; fi
done <"$list"
echo skip
