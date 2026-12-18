# Test coverage

How much of the code the automated tests run, how it is measured, and what the floor is.

## How it is measured

- **Go, statement coverage.** Both CI lanes run the whole suite with
  `-covermode=atomic -coverpkg=./...`: the `check` job on SQLite and the `postgres` job on
  PostgreSQL 17. `-coverpkg=./...` counts a statement as covered when any package's tests
  run it, so code exercised through the HTTP handlers counts even when its own package has
  few tests. The `coverage` job merges the two profiles (a statement counts if either
  engine ran it) and fails when the total is below `COVERAGE_FLOOR` in
  [ci.yml](../.github/workflows/ci.yml). The merge and the check are
  [scripts/coverage-floor.sh](../scripts/coverage-floor.sh).
- **Admin app (Svelte and TypeScript), statement coverage.** `vitest run --coverage` in the
  `check` job, with V8 coverage in a real Chromium. Every file under `frontend/src` counts,
  tested or not, except the test files themselves (`*.test.ts`, `*.spec.ts`), the test setup
  file (`src/test-setup.ts`) and type declarations (`*.d.ts`, which hold no statements). The
  number is printed by the `coverage`
  job beside the Go number; it has no floor yet.
- **Booking-page JavaScript, line coverage.** The pure logic the booking and video-room
  pages share lives in `internal/handler/assets/booking-logic.js` and `room-logic.js`, and
  their `node:test` suites run in the `check` job with Node's built-in coverage, which
  fails below 95% of lines. The rest of the framework-free page code (`embed.js`,
  `livekit-room.js`) runs only in a browser and is not measured yet.
- **What counts.** All of the project's own source, including the code this fork shares
  with upstream Calnode: the OpenSSF criterion asks for the coverage of the project's test
  suite and makes no exception for inherited code, so no Go or admin-app source is
  excluded. Third-party dependencies are not in the denominator (they are not in this
  repository), and neither is the vendored, minified LiveKit browser SDK. The two browser
  scripts named above are not yet measured at all.

## Current numbers

Measured in December 2026, with CI's commands and Go toolchain, on the pull request that
raised the floor to 80% (the admin app and booking-page rows are from the pull request that
introduced this page and were not re-measured):

| suite | statements | covered | coverage |
|---|---|---|---|
| Go, both lanes merged (the gated number) | 15,639 | 12,645 | 80.9% |
| Go, SQLite lane | 15,639 | 11,674 | 74.6% |
| Go, PostgreSQL lane | 15,639 | 12,624 | 80.7% |
| Admin app | 5,263 | 72 | 1.4% |
| Booking-page logic modules (lines, Node) | 239 | 235 | 98.3% |

The floor (80%) is set just below the merged Go number, so it stops coverage from falling.
The Go number meets the 80% statement coverage of the OpenSSF Best Practices silver level.
The project as a whole does not yet: across the Go and admin-app source together (the scope
in "What counts" above) it is 12,717 of 20,902 statements, 60.8%, because the admin app is
almost untested. For Go the next target is 90% with 80% branch coverage (gold). The largest gaps, in statements not covered:
`internal/handler` (the HTTP handlers, about 60% of all Go statements, 77.8% covered),
`internal/calendar/microsoft` and `internal/zoom`, whose OAuth callbacks call the providers'
fixed endpoints. The admin app has browser tests for the theme and the sign-in status only;
its routes are untested.

## Running it locally

```sh
go test -covermode=atomic -coverpkg=./... -coverprofile=coverage-sqlite.out ./...
CALNODE_TEST_POSTGRES_DSN='postgres://postgres:<password>@127.0.0.1:5432/calnode?sslmode=disable' \
  go test -covermode=atomic -coverpkg=./... -coverprofile=coverage-postgres.out ./...
COVERAGE_FLOOR=0 scripts/coverage-floor.sh coverage-sqlite.out coverage-postgres.out
go tool cover -html=coverage-sqlite.out     # which lines are not run

cd frontend && pnpm exec vitest run --coverage
```

The frontend build must exist first (`cd frontend && pnpm build`), because the Go binary
embeds it.

## Raising the floor

Raise `COVERAGE_FLOOR` in the same pull request that raises coverage, to just below the
new merged number. Never lower it to make a pull request pass: add the tests instead. A
test earns its place by asserting behaviour; one that only runs code to move the number
is not accepted in review.
