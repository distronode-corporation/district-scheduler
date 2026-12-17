#!/usr/bin/env bash
# Merges Go coverage profiles into one statement-coverage number, prints it beside the
# admin app's number, and fails when the Go number is below COVERAGE_FLOOR (a percentage).
# CI's `coverage` job runs it on the SQLite and PostgreSQL lanes' profiles;
# docs/TESTING-COVERAGE.md says how to produce the same profiles locally.
#
# Usage: COVERAGE_FLOOR=70 scripts/coverage-floor.sh go-a.out [go-b.out ...] [frontend-summary.json]
# Needs: Go (go tool cover) and, for the frontend summary, jq.
set -euo pipefail

floor=${COVERAGE_FLOOR:?set COVERAGE_FLOOR to the minimum Go statement coverage, in percent}
# awk reads a non-number as 0, which would pass any coverage; refuse it instead.
if ! [[ "$floor" =~ ^[0-9]+([.][0-9]+)?$ ]]; then
	echo "coverage-floor: COVERAGE_FLOOR must be a number, got '$floor'" >&2
	exit 2
fi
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

# A profile is a "mode:" line followed by one line per block: "file:range statements
# count". A block appears once per test binary and once per lane, so the merge keys on
# the block and counts its statements as covered if any copy ran. The percentage is
# computed here, unrounded, so the floor is compared with the exact ratio rather than
# with `go tool cover`'s one-decimal display. The output is only these three numbers, not
# a profile; `go tool cover -html` reads one lane's profile (docs/TESTING-COVERAGE.md).
tail -q -n +2 "${profiles[@]}" | awk '
	{ n[$1] = $2; if ($3 > 0) hit[$1] = 1 }
	END {
		for (b in n) { total += n[b]; if (b in hit) covered += n[b] }
		printf "%d %d %.4f\n", total, covered, (total ? 100 * covered / total : 0)
	}' >"$merged"
read -r statements covered total <"$merged"
printf 'Go statement coverage (%d profile(s) merged): %.2f%% (%d of %d statements)\n' \
	"${#profiles[@]}" "$total" "$covered" "$statements"

if [ -n "$frontend" ]; then
	jq -r '.total.statements | "Admin app statement coverage: \(.pct)% (\(.covered) of \(.total))"' "$frontend"
fi

if awk -v t="$total" -v f="$floor" 'BEGIN { exit !(t + 0 < f + 0) }'; then
	echo "coverage-floor: Go statement coverage ${total}% is below the floor of ${floor}%" >&2
	exit 1
fi
echo "coverage-floor: at or above the floor of ${floor}%"
