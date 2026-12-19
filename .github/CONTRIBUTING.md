# Contributing to District Scheduler

Thanks for considering a contribution! This guide covers getting the app building,
running, and tested locally. For *how the system fits together*, read
[docs/ARCHITECTURE.md](../docs/ARCHITECTURE.md) first — it's the map.

District Scheduler is Distronode Corporation's Apache-2.0 fork of
[Calnode](https://github.com/Calnode/calnode). Most of the code is shared with
upstream, so the first question on any change is which of the two it belongs to.
There is a short section on that at the bottom, and
[SUPPORT.md](SUPPORT.md) covers the same question for bug reports. Questions and ideas go
to [Discussions](https://github.com/distronode-corporation/district-scheduler/discussions),
not Issues.

How decisions are made, who holds which role and how a change is accepted are set out in
the organization's [GOVERNANCE.md](https://github.com/distronode-corporation/.github/blob/main/GOVERNANCE.md),
which applies to this repository. Where the project is heading is in
[ROADMAP.md](../ROADMAP.md).

## Prerequisites

- **Go 1.26+**; `go.mod` pins the 1.27.5 toolchain, which is what CI tests and both
  Dockerfiles build with (the SQLite build is pure-Go, so no CGO and no C toolchain)
- **Node 22.17+** (SvelteKit 3's minimum; CI uses 24) and **pnpm** (the admin UI is SvelteKit; we use `pnpm`, not npm)
- **PostgreSQL 17** (what CI's `postgres` job runs), only if you are touching SQL or the
  tenancy model. See Tests.

## Layout

- `cmd/calnode/` — entry point + CLI tools (key recovery/rotation, admin reset)
- `internal/` — the backend (handlers, booking engine, calendar providers, slots,
  mailer, worker, crypto, db). This is where most changes live.
- `frontend/` — the SvelteKit admin SPA, embedded into the Go binary at compile time
- `internal/handler/templates/*.html` — the public, server-rendered booking pages
  (separate from the Svelte app — see ARCHITECTURE §2)
- `internal/db/migrations/` — goose SQL migrations, run automatically on startup

## Build

The frontend is embedded into the binary via `go:embed`, so a build is two steps —
the `Makefile` chains them:

```bash
make build      # pnpm build in frontend/, then go build -o calnode ./cmd/calnode
```

> **Gotcha:** restarting the Go server alone won't pick up frontend changes — the
> assets are baked in at compile time. After editing anything under `frontend/`,
> re-run `make build` (or `pnpm build` then rebuild Go).

## Run locally

Minimum env to boot (a dev box can omit the encryption key — see the caveat below):

```bash
BASE_URL=http://localhost:3000 \
DATABASE_URL=sqlite://./data/calnode.db \
./calnode
```

Open `http://localhost:3000` → it redirects to `/admin/` and walks first-run setup
(create the owner, optionally connect a calendar, add an event type). Full env-var
reference and integration setup (Google/Microsoft OAuth, SMTP, Litestream) live in
[DEPLOY.md](../DEPLOY.md).

> Without `CALNODE_ENCRYPTION_KEY` on a non-https `BASE_URL`, the vault uses an
> ephemeral per-process key, so encrypted data (OAuth tokens, SMTP password) won't
> survive a restart — fine for local dev. Production (https) hard-fails without it.

Multi-tenant mode needs PostgreSQL and two DSNs (`DATABASE_URL` and
`DATABASE_ADMIN_URL`) alongside `MULTI_TENANT`; it refuses to boot with either
missing. See [docs/MULTI_TENANT.md](../docs/MULTI_TENANT.md).

## Tests

```bash
go test ./...                       # backend — keep these green
cd frontend && pnpm test:visual     # real-browser computed-style checks
```

**This fork runs on two database engines, and a test run only ever exercises one.**
`internal/dbtest` returns in-memory SQLite unless `CALNODE_TEST_POSTGRES_DSN` is
set, in which case the same tests run against PostgreSQL and the `TestPostgres_*`
cases stop skipping. If your change touches SQL, a migration, a constraint error
path or anything tenancy-related, run both:

```bash
go test ./...                                    # SQLite
CALNODE_TEST_POSTGRES_DSN='postgres://postgres:pw@127.0.0.1:5432/calnode?sslmode=disable' \
  go test ./...                                  # PostgreSQL
```

A PostgreSQL run that reports no `TestPostgres_*` cases has not tested PostgreSQL:
the DSN was ignored or unreachable and the suite quietly fell back to skipping. CI
runs both as two jobs, `check` and `postgres`.

**Run `pnpm test:visual` after touching** `frontend/src/lib/components/ui/**`,
`frontend/src/app.css`, or the theme. shadcn-svelte styles state via Tailwind
`data-*` variants that need `@custom-variant` remaps in `app.css`; miss one and the
component renders **silently unstyled** (logic works, visuals don't). Unit tests
don't catch this class of bug — only the browser assertions do. See
`frontend/TESTING.md`.

**Coverage.** CI measures statement coverage on both engines and fails if the merged Go
number drops below the floor in `ci.yml`; new behaviour comes with tests that run it. To
see the number locally, and which lines your change leaves untested:

```bash
go test -covermode=atomic -coverpkg=./... -coverprofile=coverage-sqlite.out ./...
COVERAGE_FLOOR=0 scripts/coverage-floor.sh coverage-sqlite.out
go tool cover -html=coverage-sqlite.out
cd frontend && pnpm exec vitest run --coverage
```

[docs/TESTING-COVERAGE.md](../docs/TESTING-COVERAGE.md) has the current numbers and what
counts.

## Migrations

Add a goose SQL file in `internal/db/migrations/` with the next number
(`000NN_short_name.sql`, `-- +goose Up` / `-- +goose Down`). They run on startup.
There are two dialect directories and the pair has to stay in step, which a parity
test enforces. SQLite can't easily drop columns, so `ADD COLUMN` is
reversible-by-convention only — prefer additive, nullable/defaulted columns.

## Translations

District Scheduler ships 9 locales (`en es fr fr-CA de it pt nl sv`) across the
booker-facing surfaces: booking page, manage/reschedule page, embed widget, the four
emails, and the calendar invite. The admin UI and the built-in video room are
English-only.

**Translation PRs are very welcome** - both new languages and corrections to existing
ones. **Every non-English locale is currently a machine draft with no native review**, so
if you speak one of them, fixes are genuinely valuable and will be merged readily. Small,
single-language PRs are easier to review than sweeping ones. Locale files are shared
with upstream unchanged, so a translation fix is the clearest example of a change that
should go upstream as well.

**Adding a language is adding one file:** `internal/i18n/locales/<code>.json`. No Go,
template, or frontend change is needed - `init()` globs the directory, and the language
switcher, the fallback-language setting and the public API payload all read
`SupportedLocales()`.

1. Copy `internal/i18n/locales/en.json` and translate the values. Keep every key, keep
   the key order (it keeps diffs readable), and keep printf verbs (`%s`, `%d`, `%q`)
   intact - reordering them is fine with indexed verbs (`%[2]s`), dropping them is not.
2. Name the file **BCP-47 canonical**: `pt-BR.json`, never `pt-br.json`.
3. `dow_short_*`, `month_short_*`, `date_format` and `clock_format` are data, not code -
   Go has no locale date tables. Match CLDR; the test below checks you against `Intl`.
4. Run `go test ./internal/i18n/`. Three guards will tell you exactly what is wrong:
   key parity, printf-verb parity (with `fmt` as the oracle), and a CLDR cross-check of
   the date tables (needs `node` on PATH; skipped if absent).
5. Eyeball the result: `go run ./cmd/calnode`, then
   `http://localhost:3000/book/<slug>?lang=<code>` and the manage page. Long words
   overflowing buttons is the usual surprise; check mobile width too.

Background and the full list of limitations (2-form plurals, no RTL) are in
[ARCHITECTURE.md §23](../docs/ARCHITECTURE.md).

## Conventions

- **`gofmt`** all Go; standard library style. The codebase favours small, clear
  functions with comments that explain *why*, not *what*.
- **`pnpm` only**, and `pnpm exec <tool>` for local binaries (`pnpm dlx` has a
  Windows manifest bug).
- **Read [ARCHITECTURE.md §17](../docs/ARCHITECTURE.md)** (cross-cutting gotchas) before
  editing — especially the SQLite single-connection rule (never query inside an open
  cursor), all-times-UTC, and "calendar side effects are best-effort."
- **Keep the docs honest.** If your change alters behaviour described in
  ARCHITECTURE.md, update the matching section in the same PR. The same goes for
  [docs/SECURITY-MODEL.md](../docs/SECURITY-MODEL.md) and `audit/claims.yaml` when a
  change touches authentication, tenancy, cryptography or input validation.
- **Accessibility.** The target is [WCAG 2.2](https://www.w3.org/TR/WCAG22/) level AA for
  the public booking surfaces and the admin console: every control has a label, works from
  the keyboard and shows focus, state is not carried by colour alone, and text meets the
  contrast ratios. `pnpm check` fails on any Svelte compiler warning, which includes its
  accessibility checks (`a11y_*`); fix the markup rather than adding `svelte-ignore`.
  The Go-template booking pages and the embed widget are not covered by that check, so
  test a change there with a keyboard and a screen reader.
- **`calnode`-prefixed identifiers are compatibility surfaces, not oversights.** The
  module path, the binary name, the `CALNODE_*` variables, the `X-Calnode-*` headers,
  the `calnode_*` metric names and cookies, and the `<calnode-booking>` element are all
  wire contracts shared with upstream and with already-deployed instances. Renaming one
  breaks a customer's embed or an operator's dashboard. Don't.

## Branches and images

- **`district`** is the default branch and what you branch from. A push to it publishes
  `:edge` and `:sha-<short>`.
- **`dev`** is the pre-release lane. A push to it publishes `:dev` and `:sha-<short>`
  and deliberately moves neither `:edge` nor `:latest`, so a branch can be deployed to
  a real instance and exercised before it reaches the default branch.
- **`main`** is an old snapshot of upstream that is no longer kept in step; upstream is
  merged into `district` through a sync pull request instead. Don't open PRs against `main`.
- Pin a deployment to `:sha-<short>`, never to `:dev`, `:edge` or `:latest`. Those move
  under you and then nothing records which commit an instance is running. This fork
  itself ships by digest and cuts no release lines.

## Releases

This fork ships by digest, so a release is rare. When one is cut:

1. Make sure `district` is at the commit to release, its CI is green, and CHANGELOG.md has
   a `## [X.Y.Z]` section if the release should carry hand-written notes.
2. Run the **Release** workflow on `district`, from the Actions tab or with
   `gh workflow run release.yml --ref district -f version=X.Y.Z` (needs write access).
3. The workflow refuses a malformed version (X.Y.Z, no leading zeros) or a tag that
   already exists on another commit, creates the annotated tag
   `vX.Y.Z` on that commit, signs it with gitsign (keyless: the run's GitHub Actions OIDC
   identity, no personal key and no stored secret), checks the signature, pushes the tag
   and starts **Docker publish** on it.
4. Docker publish verifies the tag again, builds and attests the image, pushes `:X.Y.Z`,
   moves `:latest` unless a newer release exists and `:X.Y` unless a newer patch of the
   same X.Y exists, and creates the GitHub Release: the CHANGELOG section, if any, followed by GitHub's generated notes
   (each pull request "by @login in #N", and New Contributors).

If the tag was pushed but starting Docker publish failed, run **Release** again with the
same version on the same `district` commit: it finds the tag already there and only starts
the publish. Running Docker publish on the tag from the Actions tab does the same.

Never push a version tag by hand: it is unsigned, so Docker publish refuses it. The Release
workflow never re-creates or moves an existing version tag; do not move or delete one by
hand either, since a published release and its image are tied to it. Tags cannot be signed
from a laptop session, because the expected signer is the workflow, not a person.
[docs/VERIFYING.md](../docs/VERIFYING.md) shows how anyone checks a tag and a release.

## Dependencies

Go module versions are set in `go.mod` and verified by the checksums in `go.sum`, and the
admin frontend's packages are locked in `frontend/pnpm-lock.yaml` (CI installs with
`pnpm install --frozen-lockfile`). Dependabot proposes Docker (but not a new Node major) and
GitHub Actions version updates weekly, once a release is 7 days old; for Go and npm it opens
security updates only, once a fixed version exists, and `audit.yml` runs govulncheck.
Choosing, pinning and tracking a dependency follows the
organization's
[dependency policy](https://github.com/distronode-corporation/.github/blob/main/GOVERNANCE.md#dependencies).

## Pull requests

1. Branch off `district`.
2. `go test ./...` green (both engines if you touched SQL); `make build` succeeds; run
   `pnpm test:visual` if you touched UI/theme.
3. Keep the change focused; explain the *why* in the PR description.
4. Sign off every commit (`git commit -s`); see the licence of contributions below.

## Licence of contributions

By contributing you agree that your contribution is licensed under the Apache License 2.0,
as section 5 of the licence provides. You keep the copyright to your work, and there is no
CLA.

Each commit carries a [Developer Certificate of Origin](https://developercertificate.org/)
sign-off: a `Signed-off-by: Your Name <you@example.com>` line that matches the commit
author's name and email exactly, apart from letter case. A plain `git commit -s` writes it
from your git `user.name` and `user.email`, so it matches when those are the author's; when
they differ, the `DCO` check fails. It certifies that you wrote the change, or otherwise
have the right to submit it under the project's licence. The check on each pull request
lists any commit without a matching sign-off, including a merge commit that carries changes
of its own (a plain GitHub "Update branch" merge needs none). To fix your own commits, set
`user.name` and `user.email` to yours, then run
`git commit --amend --no-edit --allow-empty -s --reset-author` for the last one, when it is
the only one without a sign-off, or, only when every commit on the branch is yours, fix
them all, where `<base>` is the base commit the failed check prints: run
`git fetch https://github.com/distronode-corporation/district-scheduler.git <base>` (with
`--unshallow` after `fetch` if your clone is shallow), then
`git rebase --reapply-cherry-picks --empty=keep --exec 'git commit --amend --no-edit --allow-empty -s --reset-author' <base>`.
That rebase keeps a commit even when its patch is already upstream, and resets the author
of every commit it replays; when the author is already right,
`git rebase --reapply-cherry-picks --empty=keep --signoff <base>` is enough. A rebase leaves
out merge commits: a merge of `district` into your branch is not
needed after it, but a change made only inside a merge commit is dropped, so check the
result before pushing. Commits that arrive from upstream Calnode in a sync pull request,
and Dependabot's commits in its own pull requests, are exempt. A sign-off can only be given
by the commit's author: if a pull request carries someone else's unsigned commit, ask them
to sign it off (or to resubmit it), rather than adding your own. Like the DCO itself, the
check relies on the identities in the commits: it records a statement, it does not prove
one. Earlier history is not rewritten.

## Should this go upstream instead?

Most of this code is Calnode's, and a fix in shared code is worth more upstream than
here, because every deployment gets it rather than only ours. Rough test: if the change
would make sense on an instance that runs SQLite, single-tenant and no platform API,
it is upstream's.

- **Say so in the PR.** The template has a checkbox for it. That is all that is needed;
  you don't have to open the upstream PR yourself.
- **We do forward changes**, under our own name and crediting you, and we ask you first.
  Note that upstream **does** require a CLA, so if you would rather not sign one we
  simply keep the change here and say so.
- **Fork-only code is ours to fix**: multi-tenant mode, the platform API, row-level
  security, the PostgreSQL build and the `Dockerfile.district` image do not exist
  upstream. Send those here.
- If you would rather just open it upstream in the first place, please do. We track
  their releases and it will reach us.

The project's distributed code remains [Apache-2.0](../LICENSE). "Calnode" is upstream's
project name and mark (see [TRADEMARK.md](../TRADEMARK.md)), which is why this fork is
named and branded differently.
