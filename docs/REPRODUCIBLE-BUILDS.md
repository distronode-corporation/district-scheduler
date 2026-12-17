# Repeatable builds

Building the same commit twice gives the same bytes. CI proves it on every pull request and every
push to `district` in the `repeatable` job of [ci.yml](../.github/workflows/ci.yml), which runs
[scripts/repeatable-build.sh](../scripts/repeatable-build.sh): two builds of one commit, in
two separate checkouts with two empty Go build caches, compared byte for byte.

## What is compared

- **The server binary**, built as the published image builds it (`Dockerfile.district`):
  `CGO_ENABLED=0`, `GOOS=linux`, `-ldflags "-s -w -X ...Version=... -X ...Commit=..."`,
  plus `-trimpath`, so the two checkout paths cannot leak into the binary.
- **The admin app bundle** (`frontend/build`), which the binary embeds, as a sorted list of
  per-file SHA-256 hashes, so a difference names the file.

## Why the inputs are fixed

| input | pinned by |
|---|---|
| Go toolchain | `toolchain` line in `go.mod`, which CI's `setup-go` installs; locally, the default `GOTOOLCHAIN=auto` fetches it, and the script prints the version it used |
| Go modules | `go.sum` |
| Node packages | `frontend/pnpm-lock.yaml`, installed with `--frozen-lockfile` |
| Admin app version name | the commit (`frontend/svelte.config.js`; the image build passes it as `COMMIT`); SvelteKit's default, the build time, would change every chunk hash |
| pnpm | `packageManager` in `frontend/package.json` and the version in CI |
| Build metadata | the version string and commit are passed with `-ldflags -X`; nothing reads the clock |
| Timestamps | `SOURCE_DATE_EPOCH` is set to the commit time for any tool that reads it; nothing in the build reads the clock today |
| Container base images | pinned by digest in `Dockerfile.district` |

## Run it yourself

With Git, pnpm and a Go toolchain installed, on a clean checkout:

```sh
scripts/repeatable-build.sh            # output in ./repeatable-out
GOARCH=arm64 scripts/repeatable-build.sh /tmp/rb-arm64
```

It prints the SHA-256 of both binaries and exits 0 only when they and the two frontend
bundles are identical.

## What is not covered yet

The check compares two builds on one machine. Two further steps are planned (see
[ROADMAP.md](../ROADMAP.md)): comparing a local rebuild against the binary inside a
published image, and rebuilding the container image itself to the same digest.
