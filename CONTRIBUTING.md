# Contributing

## Build and run

You need Go 1.27.4 or newer and `git`:

```sh
go build -o oxred .
./oxred --help
```

Useful checks before opening a pull request:

```sh
gofmt -l .
go vet ./...
go test ./...
```

`go test ./...` is not the full selftest: most fixtures expect the runner environment prepared by `selftest.sh`.

## Selftest

Run the suite as:

```sh
./selftest.sh
```

The script reads three environment variables:

- `TMPDIR` — parent of its runner cache, defaulting to `/tmp` when unset. The cache is `${TMPDIR}/oxred-selftest`.
- `OXRED_PYTHON` — a Python interpreter with pytest already installed. When unset, the script creates a virtual environment in the cache and installs the pinned pytest release; `uv` is required for that path.
- `OXRED_NODE_MODULES` — a `node_modules` directory containing the pinned Vitest and TypeScript releases. When unset, the script installs them with `npm`; Node.js and npm are required for that path.

A missing runner is a failure, not a skip. The suite covers Go, pytest and Vitest fixtures, verdict folding, cheating detectors and the isolation guards.

Run it on macOS for the full suite: the sandbox tests exercise `sandbox-exec`, which exists only on macOS. On other operating systems oxred still runs, but the sandbox-specific coverage is absent or reduced and test code is not confined by that mechanism.

## Changes to behaviour

Keep the machine-readable contract deliberate:

- verdict names and exit codes belong in `docs/verdicts.md`;
- CLI flags belong in `docs/cli.md` and `--help`;
- detector names and gate behaviour belong in `docs/detectors.md`;
- sandbox claims belong in `docs/safety.md` and must match `sandbox.go` and `isolate.go`.

Use Conventional Commits (`feat:`, `fix:`, `docs:`, `ci:`, ...): release-please builds release notes from them.

## Pull requests

Keep a pull request focused. Run the checks above, or the narrowest meaningful subset for a documentation-only change, and say what you ran. Add or update documentation in the same change when behaviour changes, and update `docs/INDEX.md` when adding or renaming a document.

Do not include credentials, personal data, private hostnames or customer data in code, tests, fixtures, documentation or commit messages.
