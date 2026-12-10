# oxred

## What oxred does

oxred checks whether the tests added or changed by a pull request really guard that pull request's production change.
It runs those tests at the PR head, then reruns them against a throwaway copy in which the production change is reverted to the merge-base: a guarding test must pass at head and fail on the reverted code by a real test failure (an assertion, panic, or wrong value), not by a build, import, or collection error.
For Go (`go test -json`), TypeScript/JavaScript (Vitest JSON reporter), and Python (pytest JUnit XML), it also checks pre-existing tests for regressions, can run held-out tests, and reports diff-level test-cheating patterns, the changed production lines no test executes and the changed lines no test notices beside a machine-readable verdict.
A repository can also declare mechanical paired-change rules in `.oxred/policy.toml` at the base commit — a change under `web/` must bump the `sw.js` cache version, a new plan doc must carry front matter and an index entry, and so on — and oxred checks them as a stage of its own, so mechanical misses surface before the LLM reviewers see the PR. The config is read from the base commit, never the head, so a PR cannot relax its own rules; no file at base means the stage is skipped and nothing changes. A violated rule turns a run that flags nothing (`RED`, or a verdict like `NO_PROD_CHANGE` where oxred could judge no test) into `POLICY_FAIL` (exit 22); any other verdict is kept and the report carries `policy_ok: false` with the failed rules. See the [CLI reference](docs/cli.md#policy-rules-oxredpolicytoml) for the config format.

## Why it exists

A coding agent, or a hurried human, can ship a fix together with a test that passes whether or not the fix is there: the test calls a helper instead of the changed path, its assertion cannot fail, it is skipped, or it "fails" on the old code only because a new symbol does not compile.
A green CI run does not catch any of that.
Pass/fail comes from the runner's structured output, never from matching prose. For TypeScript and Python, failure messages are also matched only to tell API-shape errors from behaviour failures.

## Install

```
go install github.com/anatolykoptev/oxred@latest
```

Go 1.27.4 or newer is required to build oxred. At run time you need `git`; `go` for Go repositories; `node` plus the checked repository's own `vitest` and `typescript` for TypeScript/JavaScript repositories (TypeScript must be 6 or older because TypeScript 7 has no stable JavaScript compiler API yet); and `python3` with `pytest` for Python repositories.

## Quick start

Check a pull request (this uses `gh` to resolve the PR's base and head commits):

```
oxred --repo PATH --pr N
```

Or check any two revisions directly:

```
oxred --repo PATH --base BASE --head HEAD
```

`--base` and `--head` may be any commits. oxred always compares `merge-base(BASE, HEAD)` with `HEAD`, so passing the base branch tip is fine.
The JSON summary goes to stdout (or to `--json`), and a short human report goes to stderr.

`oxred recheck` re-runs the PRs that were flagged after a fix push and records what became of the rest; `oxred stats` then reports how each flagged PR ended and on which attempt each came clean (see the [CLI reference](docs/cli.md#oxred-recheck)).

An exit code of 0 is the `RED` verdict: every non-exempt diff-derived test failed on the reverted production code, twice, by a real test failure. Every other verdict is nonzero; read the [verdict reference](docs/verdicts.md) before automating around it.

## Documentation

- [CLI reference](docs/cli.md) — every flag and environment variable
- [Verdicts, exit codes and JSON](docs/verdicts.md)
- [How oxred decides](docs/how-it-decides.md)
- [Detector reference](docs/detectors.md)
- [Safety and isolation model](docs/safety.md)
- [Known limits](docs/limits.md)
- [Self-test coverage](docs/selftests.md)
- [Prior art and credits](docs/prior-art.md)
- [Contributing](CONTRIBUTING.md)
- [Security policy](SECURITY.md)

The complete document map is [docs/INDEX.md](docs/INDEX.md).

## License

Apache-2.0, see [LICENSE](LICENSE).
