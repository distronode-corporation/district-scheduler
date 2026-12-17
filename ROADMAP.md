# Roadmap

What District Scheduler intends to do, and not do, from January to December 2027. It is a
statement of intent by the maintainers, not a promise of dates: Distronode Corporation runs
this fork as the scheduling engine behind District AI, and production needs come first.
Changes to this file go through a pull request like any other change, so its history is the
record of what moved and why. Decisions are made as described in the organization's
[GOVERNANCE.md](https://github.com/distronode-corporation/.github/blob/main/GOVERNANCE.md).

## Will do

- **Keep up with upstream Calnode.** Merge upstream into `district` through a sync pull
  request at least once a quarter, and sooner when upstream ships a security fix. Send the
  fork's fixes to shared code upstream, as now.
- **Keep the multi-tenant mode sound.** `MULTI_TENANT`, the PostgreSQL paths, row-level
  security and the platform API are what this fork exists for. Each change there keeps its
  proof tests, its entry in [audit/claims.yaml](audit/claims.yaml) and its section in
  [docs/MULTI_TENANT.md](docs/MULTI_TENANT.md) current.
- **Stay current on dependencies and the Go toolchain.** Dependabot proposes updates every
  week and `govulncheck` runs on every change; a vulnerability in a dependency is fixed within 60 days of its disclosure,
  usually much sooner, and a reported vulnerability in this code follows the timeline in
  [SECURITY.md](SECURITY.md).
- **Publish an OpenAPI description of the HTTP API** (already listed in the README).
- **Raise the test bar.** Statement coverage is measured in CI, with a floor just below
  today's number that only moves up ([docs/TESTING-COVERAGE.md](docs/TESTING-COVERAGE.md)).
  The target is 80% statement coverage for Go, then 90% with branch coverage measured for
  Go and the admin app, and more tests for the admin app, which has few today.
- **Work toward the OpenSSF Best Practices gold level**: per-file licence information
  (through `REUSE.toml`, so files shared with upstream stay unchanged), a documented
  third-party rebuild that reproduces the published image, and a recorded security review
  of the fork's own code.
- **Keep the security documentation true**: [SECURITY-MODEL.md](docs/SECURITY-MODEL.md) and
  the claims manifest change in the same pull request as the code they describe.

## Will not do

- **No release lines, no backports.** The fork ships by image digest from `district`
  (see the README's "Releases and versioning"); the fix for an old digest is the newest one.
- **No paywalled features.** Everything in the code stays Apache-2.0 and self-hostable.
- **No NethServer 8 module or other distribution packaging.** Upstream maintains its own;
  this fork deleted it and will not bring it back.
- **No translation of the admin console** in this period. The public booking surfaces stay
  translated; the admin app stays English.
- **No call or meeting recording in multi-tenant mode.** `MEETING_RECORDING` stays off
  there; single-tenant operators can still turn it on for their own instance.
- **No second server-side database engine** beyond SQLite and PostgreSQL.

## How to influence it

Open a [Discussion](https://github.com/distronode-corporation/district-scheduler/discussions)
with the use case. If the change belongs to the scheduling engine as a whole, it is often
better proposed upstream in Calnode (see [CONTRIBUTING.md](.github/CONTRIBUTING.md)).
