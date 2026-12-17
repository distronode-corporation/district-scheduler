#!/usr/bin/env bash
# Builds the server binary twice from the same commit, in two fresh directories with
# two empty Go build caches, and fails unless both builds are byte-for-byte identical.
# Each build compiles the admin app first, because the binary go:embeds it, so the
# frontend bundle is compared as well. CI runs this as the `repeatable` job;
# docs/REPRODUCIBLE-BUILDS.md explains the inputs and how to run it yourself.
#
# Usage: scripts/repeatable-build.sh [output-dir]
# Needs: git, Go (the go.mod toolchain is fetched automatically), pnpm, sha256sum.
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
# Resolve the output directory against the caller's directory before moving to the repo.
out=${1:-"$repo/repeatable-out"}
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$repo"
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
	echo "repeatable-build: the working tree has uncommitted changes; commit or stash them first" >&2
	exit 2
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/repeatable.XXXXXX")
# shellcheck disable=SC2329 # invoked by the EXIT trap below
cleanup() {
	for d in a b; do
		git -C "$repo" worktree remove --force "$work/$d" >/dev/null 2>&1 || true
	done
	rm -rf "$work"
}
trap cleanup EXIT

commit=$(git rev-parse HEAD)
# Nothing in this build reads a clock today; the variable pins any tool that starts to.
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct HEAD)
export SOURCE_DATE_EPOCH

# The same settings the published image uses (Dockerfile.district), plus -trimpath so
# the two checkout paths, which differ on purpose, cannot leak into the binary.
export CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH:-amd64}
ldflags="-s -w -X github.com/calnode/calnode/internal/buildinfo.Version=repeatable -X github.com/calnode/calnode/internal/buildinfo.Commit=$commit"

build() {
	local name=$1 dir="$work/$1"
	git worktree add --quiet --detach "$dir" "$commit"
	(cd "$dir/frontend" && pnpm install --frozen-lockfile --silent && pnpm build >/dev/null)
	(cd "$dir" && GOCACHE="$work/gocache-$name" go build -trimpath -ldflags="$ldflags" -o "$out/district-scheduler-$name" ./cmd/calnode)
	# The embedded bundle, as a sorted list of file hashes, so a difference names its file.
	(cd "$dir/frontend/build" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum) >"$out/frontend-$name.sha256"
}

build a
build b

status=0
if ! cmp -s "$out/frontend-a.sha256" "$out/frontend-b.sha256"; then
	echo "repeatable-build: the frontend bundles differ:" >&2
	diff "$out/frontend-a.sha256" "$out/frontend-b.sha256" >&2 || true
	status=1
fi
if ! cmp -s "$out/district-scheduler-a" "$out/district-scheduler-b"; then
	echo "repeatable-build: the binaries differ" >&2
	status=1
fi
(cd "$out" && sha256sum "district-scheduler-a" "district-scheduler-b")
if [ "$status" -eq 0 ]; then
	echo "repeatable-build: identical: commit $commit, $GOOS/$GOARCH, $(go env GOVERSION)"
fi
exit "$status"
