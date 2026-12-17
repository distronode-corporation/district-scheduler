#!/usr/bin/env bash
# Merges Go coverage profiles into one statement-coverage number, prints it beside the
# admin app's number, and fails when the Go number is below COVERAGE_FLOOR (a percentage).
# CI's `coverage` job runs it on the SQLite and PostgreSQL lanes' profiles;
# docs/TESTING-COVERAGE.md says how to produce the same profiles locally.
#
# Usage: COVERAGE_FLOOR=63 scripts/coverage-floor.sh go-a.out [go-b.out ...] [frontend-summary.json]
# Needs: Go (go tool cover) and, for the frontend summary, jq.
set -euo pipefail

floor=${COVERAGE_FLOOR:?set COVERAGE_FLOOR to the minimum Go statement coverage, in percent}
merged=$(mktemp "${TMPDIR:-/tmp}/coverage-merged.XXXXXX")
trap 'rm -f "$merged"' EXIT

profiles=()
frontend=""
for f in "$@"; do
	case "$f" in
	*.json) frontend=$f ;;
	*) profiles+=("$f") ;;
	esac
done
if [ "${#profiles[@]}" -eq 0 ]; then
	echo "coverage-floor: no Go coverage profile given" >&2
	exit 2
fi

# A profile is a "mode:" line followed by one line per block. go tool cover adds the
# counts of a block that appears more than once, so concatenating the lanes' blocks
# under one header is the merge: a statement counts as covered if either lane ran it.
head -n 1 "${profiles[0]}" >"$merged"
for f in "${profiles[@]}"; do
	tail -n +2 "$f" >>"$merged"
done

total=$(go tool cover -func="$merged" | awk '$1 == "total:" { sub(/%/, "", $NF); print $NF }')
echo "Go statement coverage (${#profiles[@]} profile(s) merged): ${total}%"

if [ -n "$frontend" ]; then
	jq -r '.total.statements | "Admin app statement coverage: \(.pct)% (\(.covered) of \(.total))"' "$frontend"
fi

if awk -v t="$total" -v f="$floor" 'BEGIN { exit !(t + 0 < f + 0) }'; then
	echo "coverage-floor: Go statement coverage ${total}% is below the floor of ${floor}%" >&2
	exit 1
fi
echo "coverage-floor: at or above the floor of ${floor}%"
