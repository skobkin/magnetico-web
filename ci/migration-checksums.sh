#!/bin/sh
# Published schema migrations are immutable (docs/wip/10-automatic-schema-migrations-plan.md §3):
# every line of a migrations/checksums.txt at the merge target must still be there, in the same
# order, at the start of the same file in the working tree. Lines may only be appended.
#
# usage: sh ci/migration-checksums.sh <ref of the merge target>
set -eu
ref="$1"
status=0
lines() { grep -v '^#' | grep -v '^[[:space:]]*$' || true; }
for f in $(git ls-tree -r --name-only "$ref" | grep '/migrations/checksums\.txt$' || true); do
	if [ ! -f "$f" ]; then
		echo "$f exists at $ref and was removed: published migrations are immutable"
		status=1
		continue
	fi
	old=$(git show "$ref:$f" | lines)
	n=$(printf '%s\n' "$old" | grep -c . || true)
	new=$(lines < "$f" | head -n "$n")
	if [ "$old" != "$new" ]; then
		echo "$f: a published line changed or disappeared (only appending is allowed):"
		printf '%s\n' "$old" > /tmp/migration-checksums.old
		printf '%s\n' "$new" > /tmp/migration-checksums.new
		diff /tmp/migration-checksums.old /tmp/migration-checksums.new || true
		status=1
	fi
done
[ "$status" -eq 0 ] && echo "migration checksums: append-only against $ref"
exit "$status"
