#!/usr/bin/env bash
# Installs gitsign and checks a release tag's keyless signature. Release tags are created
# and signed by .github/workflows/release.yml with gitsign, using that workflow run's own
# GitHub Actions OIDC identity (Sigstore keyless: no stored key, no secret); the release
# procedure is in CONTRIBUTING.md, "Releases", and docs/VERIFYING.md says how anyone can
# check a tag. The workflows call this script so the pinned gitsign version, its checksum
# and the expected signer identity live in one place.
#
# Usage:
#   scripts/release-tag.sh install        download gitsign, check its SHA-256, put it on PATH
#   scripts/release-tag.sh verify vX.Y.Z  fetch that annotated tag from origin and verify it
# Needs: curl, sha256sum, git; `install` writes under RUNNER_TEMP and appends to GITHUB_PATH
# when they are set (in GitHub Actions), else under TMPDIR and prints the directory.
# `verify` uses the copy `install` left there when it exists, else gitsign from PATH, so
# `install` then `verify` works outside GitHub Actions without touching PATH.
set -euo pipefail

# sigstore/gitsign release v0.18.0, linux_amd64 binary. The digest is the one in that
# release's checksums.txt, which also matches the digest GitHub records for the asset.
GITSIGN_VERSION=0.18.0
GITSIGN_SHA256=2bc625472a08fea3bb6a57982c7d8b4978d1032251d305ceef3bf2ded0ca4483

# The certificate a release tag must carry: issued by Fulcio to release.yml on the default
# branch of this repository, after it checked a GitHub Actions OIDC token.
SIGNER_IDENTITY=https://github.com/distronode-corporation/district-scheduler/.github/workflows/release.yml@refs/heads/district
SIGNER_ISSUER=https://token.actions.githubusercontent.com

die() {
	echo "release-tag: $*" >&2
	exit 1
}

# Where `install` puts the pinned binary; `verify` looks here first.
GITSIGN_DIR="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/gitsign-${GITSIGN_VERSION}"

# No other user may be able to replace $1 or anything on the way to it: each directory from
# / down must belong to root or to us, and must not be writable by everyone unless it is
# sticky (as /tmp is, where nobody can rename or delete another user's entries). Checked on
# the path as written and on the path with its symbolic links resolved.
safe_path() {
	local p uid
	uid=$(id -u)
	for p in "$1" "$(cd -P "$1" && pwd)"; do
		while :; do
			[ -n "$(find -H "$p" -maxdepth 0 \( -user 0 -o -user "$uid" \) \
				! \( -perm -0002 ! -perm -1000 \) -print)" ] ||
				die "$p could be replaced by another user; refusing to keep gitsign under it"
			[ "$p" = / ] && break
			p=${p%/*}
			p=${p:-/}
		done
	done
}

# The directory must be ours and closed to everyone else: under a shared /tmp another user
# could create it first and plant a binary, or swap ours after it was checked.
own_dir() {
	local dir=$1
	case $dir in
	/*) ;;
	*) dir=$PWD/$dir ;;
	esac
	[ ! -L "$dir" ] || die "$dir is a symbolic link; refusing it"
	[ -e "$dir" ] || { mkdir -p "${dir%/*}" && mkdir -m 0700 "$dir"; }
	[ -d "$dir" ] && [ -O "$dir" ] || die "$dir is not a directory you own; refusing it"
	chmod 0700 "$dir"
	safe_path "$dir"
}

pinned() {
	echo "${GITSIGN_SHA256}  $1" | sha256sum -c - >/dev/null 2>&1
}

install_gitsign() {
	local dir=$GITSIGN_DIR
	local url="https://github.com/sigstore/gitsign/releases/download/v${GITSIGN_VERSION}/gitsign_${GITSIGN_VERSION}_linux_amd64"
	own_dir "$dir"
	rm -f "$dir/gitsign"
	curl -fsSL --retry 3 -o "$dir/gitsign" "$url"
	pinned "$dir/gitsign" ||
		die "gitsign download does not match the pinned SHA-256; refusing to use it"
	chmod 0755 "$dir/gitsign"
	if [ -n "${GITHUB_PATH:-}" ]; then
		echo "$dir" >>"$GITHUB_PATH"
	else
		echo "$dir"
	fi
}

verify_tag() {
	local tag=$1
	# The same rule as release.yml: X.Y.Z with no leading zeros.
	local n='(0|[1-9][0-9]*)'
	[[ "$tag" =~ ^v$n\.$n\.$n$ ]] || die "not a release tag: '$tag'"
	# actions/checkout can leave a tag ref pointing straight at the commit, which drops the
	# annotated tag object that carries the signature, so fetch the tag object itself.
	git fetch --quiet --no-tags --force origin "refs/tags/${tag}:refs/tags/${tag}"
	[ "$(git cat-file -t "refs/tags/${tag}")" = tag ] ||
		die "$tag is a lightweight tag; a release tag must be an annotated, signed tag"
	# The signature covers the tag object, whose `tag` header names the version it was made
	# for, but not the ref that points at it: refs/tags/v9.9.9 can point at the signed v1.2.3
	# object and still verify. So the header must name this ref, and its `type` must be a
	# commit (a release is a commit, never a tree, a blob or another tag).
	local header named target
	header=$(git cat-file tag "refs/tags/${tag}" | awk '/^$/ {exit} {print}')
	named=$(printf '%s\n' "$header" | awk '$1 == "tag" {print $2; exit}')
	target=$(printf '%s\n' "$header" | awk '$1 == "type" {print $2; exit}')
	[ "$named" = "$tag" ] ||
		die "refs/tags/${tag} points at the signed tag object for '${named}'; refusing it"
	[ "$target" = commit ] ||
		die "$tag tags a ${target:-unknown object}, not a commit; refusing it"
	# The copy `install` left is checked again before it runs. One found on PATH is the
	# caller's own choice of binary and is run as it is.
	local gitsign=gitsign
	if [ -e "$GITSIGN_DIR/gitsign" ]; then
		own_dir "$GITSIGN_DIR"
		[ -O "$GITSIGN_DIR/gitsign" ] && pinned "$GITSIGN_DIR/gitsign" ||
			die "$GITSIGN_DIR/gitsign is not the pinned gitsign ${GITSIGN_VERSION}; refusing to run it"
		gitsign="$GITSIGN_DIR/gitsign"
	elif ! command -v gitsign >/dev/null; then
		die "gitsign not found; run '$0 install' first"
	fi
	"$gitsign" verify-tag "$tag" \
		--certificate-identity "$SIGNER_IDENTITY" \
		--certificate-oidc-issuer "$SIGNER_ISSUER"
}

case "${1:-}" in
install) install_gitsign ;;
verify)
	[ $# -eq 2 ] || die "usage: $0 verify vX.Y.Z"
	verify_tag "$2"
	;;
*) die "usage: $0 install | verify vX.Y.Z" ;;
esac
