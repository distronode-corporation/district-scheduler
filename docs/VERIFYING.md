# Verifying a published image or release tag

District Scheduler is released as a container image,
`ghcr.io/distronode-corporation/district-scheduler`, published by the
[Docker publish](../.github/workflows/docker-publish.yml) workflow on every push to
`district` and `dev`, and on any `vX.Y.Z` version tag (which also cuts a GitHub Release, and
moves `:latest` unless a newer release exists; this fork has published none so far). All three paths are signed the same
way. The fork publishes no source tarballs or binaries of its own; the
image is the release. Pin it by digest (see the README, "Releases and versioning").
Version tags are signed too, from the first one this fork cuts; see
[Verify a release tag](#verify-a-release-tag) below.

## What is signed

Every image the workflow pushes gets a **build provenance attestation**: a
[SLSA provenance v1](https://slsa.dev/provenance/v1) statement naming the image's digest,
the repository, the workflow file, the commit and the run that built it. The attestation
is signed with [Sigstore](https://www.sigstore.dev/) keyless signing:

- the signing key is generated for that one run and never stored;
- Sigstore's certificate authority, Fulcio, issues a short-lived certificate for it only
  after checking the run's GitHub Actions OIDC token, so the certificate names the exact
  workflow that ran (for example
  `https://github.com/distronode-corporation/district-scheduler/.github/workflows/docker-publish.yml@refs/heads/district`,
  issuer `https://token.actions.githubusercontent.com`);
- the signature is recorded in Sigstore's public transparency log, Rekor.

The signed subject is the digest of the multi-architecture image **index**, which is the
digest a deployment pins and the one `crane digest` or `docker buildx imagetools inspect`
prints for a tag.

The attestation is made in the same run, just after the push. A digest that does not
verify, for instance one from a run that stopped in between, is not a release: do not
deploy it, use a digest that verifies.

## Where the public keys come from

There is no long-lived project key to download. What you trust instead is Sigstore's public
root of trust (the Fulcio certificate authority and the Rekor log keys), distributed through
Sigstore's TUF repository, plus the identity in the certificate. The GitHub CLI ships with
that trust root and refreshes it; to see it, or to keep a copy, run
`gh attestation trusted-root`.

## Verify with the GitHub CLI

With the [GitHub CLI](https://cli.github.com/) (`gh`), signed in to any GitHub account. The
image is public, so no registry login is needed; behind a mirror or with a private copy,
log in to that registry first (`docker login`), since `gh` reads the image's digest from it.

```sh
gh attestation verify \
  oci://ghcr.io/distronode-corporation/district-scheduler@sha256:<digest> \
  --repo distronode-corporation/district-scheduler \
  --signer-workflow distronode-corporation/district-scheduler/.github/workflows/docker-publish.yml \
  --source-ref refs/heads/district
```

It exits 0 only when a provenance attestation for that exact digest exists, its signature
chains to Sigstore's root, the certificate was issued to the named workflow in this
repository, and the log entry is present. Add `--format json` to see the statement,
including the commit (`verificationResult.statement.predicate.buildDefinition.resolvedDependencies`)
and the run (`runDetails`, beside `buildDefinition`).
`--source-ref` accepts only images built from that ref: `refs/heads/district` for the
default branch's images, `refs/heads/dev` for a `:dev` image, or `refs/tags/vX.Y.Z` for a
version tag.

## Verify from a saved bundle

Useful when the GitHub API is unreachable or rate-limited at verification time, or to
keep the evidence beside a deployment record.

```sh
# Once, with network access: the attestation bundle and Sigstore's trust root.
gh attestation download \
  oci://ghcr.io/distronode-corporation/district-scheduler@sha256:<digest> \
  --repo distronode-corporation/district-scheduler
gh attestation trusted-root > trusted_root.jsonl

# Later, from those two files:
gh attestation verify \
  oci://ghcr.io/distronode-corporation/district-scheduler@sha256:<digest> \
  --repo distronode-corporation/district-scheduler \
  --signer-workflow distronode-corporation/district-scheduler/.github/workflows/docker-publish.yml \
  --source-ref refs/heads/district \
  --bundle sha256:<digest>.jsonl \
  --custom-trusted-root trusted_root.jsonl
```

## Verify a release tag

Release tags (`vX.Y.Z`) are created by the [Release](../.github/workflows/release.yml)
workflow, never pushed by hand, and signed there with [gitsign](https://github.com/sigstore/gitsign),
Sigstore's keyless signing for git. As with the image, there is no project key: Fulcio
issues the run a short-lived certificate after checking its GitHub Actions OIDC token, and
the signature is recorded in Rekor. The certificate names:

- identity `https://github.com/distronode-corporation/district-scheduler/.github/workflows/release.yml@refs/heads/district`
- issuer `https://token.actions.githubusercontent.com`

Upstream Calnode's tags, which this repository inherits, are upstream's and are not signed
this way.

[Install gitsign](https://github.com/sigstore/gitsign#installation) (no configuration is
needed to verify), then, in a clone of this repository:

```sh
git fetch origin tag vX.Y.Z
gitsign verify-tag vX.Y.Z \
  --certificate-identity https://github.com/distronode-corporation/district-scheduler/.github/workflows/release.yml@refs/heads/district \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

It exits 0 only when the tag's signature is valid, its certificate chains to Sigstore's
root and was issued to that workflow on the default branch, and the signature is in the
Rekor log. Plain `git verify-tag` (with `gpg.format x509` and `gpg.x509.program gitsign`
set) checks the signature and prints the signer, but does not require a particular
identity, so prefer `gitsign verify-tag`. The signature covers the tag object, not the ref
that points at it, so also check that `git cat-file tag vX.Y.Z` starts with
`object <sha>`, `type commit` and `tag vX.Y.Z`, naming this version; `scripts/release-tag.sh
verify vX.Y.Z` does both checks. `git rev-parse vX.Y.Z^{commit}` then prints the commit the
release is.

The [Docker publish](../.github/workflows/docker-publish.yml) workflow runs the same check
on a version tag before it pushes anything, so an unsigned or wrongly signed tag gets no
image and no GitHub Release.

### Verify a GitHub Release

A GitHub Release is created only by that publish run, after the tag verified and the image
was built and attested. To check one, verify its tag as above, then verify the image it
ships with the image command earlier in this document, built from the tag:

```sh
gh attestation verify \
  oci://ghcr.io/distronode-corporation/district-scheduler@sha256:<digest> \
  --repo distronode-corporation/district-scheduler \
  --signer-workflow distronode-corporation/district-scheduler/.github/workflows/docker-publish.yml \
  --source-ref refs/tags/vX.Y.Z
```

where `<digest>` is the one `docker buildx imagetools inspect
ghcr.io/distronode-corporation/district-scheduler:X.Y.Z` prints. The attestation's commit
should be the one the tag points at; add these flags to the command above to print it, and
compare it with `git rev-parse vX.Y.Z^{commit}`:

```sh
  --format json --jq '.[]
    | select(.verificationResult.statement.predicateType == "https://slsa.dev/provenance/v1")
    | .verificationResult.statement.predicate.buildDefinition.resolvedDependencies[]
    | select(.digest.gitCommit) | .digest.gitCommit'
```

The Release's text is notes, not evidence: it is not signed, and an account with write access
can edit it.

## What a passing check does and does not tell you

It proves the image was built by this repository's publish workflow, from the commit the
statement names, and has not changed since. It does not by itself prove the commit was
reviewed (the default branch's rules require that) or that the build is reproducible from
source; for the latter, see [REPRODUCIBLE-BUILDS.md](REPRODUCIBLE-BUILDS.md).

Images pulled through a mirror keep their digest, so the same command verifies them as
long as you pass the original `ghcr.io` name.
