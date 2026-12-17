# Verifying a published image

District Scheduler is released as a container image,
`ghcr.io/distronode-corporation/district-scheduler`, published by the
[Docker publish](../.github/workflows/docker-publish.yml) workflow on every push to
`district` and `dev`, and on any `vX.Y.Z` version tag (which also moves `:latest` and cuts a
GitHub Release; this fork has published none so far). All three paths are signed the same
way. The fork publishes no source tarballs or binaries of its own; the
image is the release. Pin it by digest (see the README, "Releases and versioning").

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
including the commit (`resolvedDependencies`) and the run (`runDetails`).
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

## What a passing check does and does not tell you

It proves the image was built by this repository's publish workflow, from the commit the
statement names, and has not changed since. It does not by itself prove the commit was
reviewed (the default branch's rules require that) or that the build is reproducible from
source; for the latter, see [REPRODUCIBLE-BUILDS.md](REPRODUCIBLE-BUILDS.md).

Images pulled through a mirror keep their digest, so the same command verifies them as
long as you pass the original `ghcr.io` name.
