# oxred

## What oxred does

oxred checks whether the tests added or changed by a pull request really guard that pull request's production change.
It runs those tests at the PR head, then reruns them against a throwaway copy in which the production change is reverted to the merge-base: a guarding test must pass at head and fail on the reverted code or a [qualifying Go line mutant](docs/verdicts.md#line-mutant-evidence) by a real test failure (an assertion, panic, or wrong value), not by a build, import, or collection error.
For Go (`go test -json`), TypeScript/JavaScript (Vitest JSON reporter), Python (pytest JUnit XML), and Rust (`cargo test`), it also checks pre-existing tests for regressions, can run held-out tests, and reports diff-level test-cheating patterns, the changed production lines no test executes and the changed lines no test notices beside a machine-readable verdict.
A repository can also declare mechanical paired-change rules in `.oxred/policy.toml` at the base commit — a change under `web/` must bump the `sw.js` cache version, a new plan doc must carry front matter and an index entry, and so on — and oxred checks them as a stage of its own, so mechanical misses surface before the LLM reviewers see the PR. The config is read from the base commit, never the head, so a PR cannot relax its own rules; no file at base means the stage is skipped and nothing changes. A violated rule turns a run that flags nothing (`RED`, or a verdict like `NO_PROD_CHANGE` where oxred could judge no test) into `POLICY_FAIL` (exit 22); any other verdict is kept and the report carries `policy_ok: false` with the failed rules. See the [CLI reference](docs/cli.md#policy-rules-oxredpolicytoml) for the config format.

## Why it exists

A coding agent, or a hurried human, can ship a fix together with a test that passes whether or not the fix is there: the test calls a helper instead of the changed path, its assertion cannot fail, it is skipped, or it "fails" on the old code only because a new symbol does not compile.
A green CI run does not catch any of that.
Pass/fail comes from the runner's structured output, never from matching prose. For TypeScript and Python, failure messages are also matched only to tell API-shape errors from behaviour failures.

## How oxred compares

| Tool | What it does | How oxred differs |
|---|---|---|
| [redgreen-check](https://github.com/b84330808/redgreen-check) | Revert-and-rerun: the change's tests must pass at head and fail in a worktree with only the non-test changes reverted (pytest, jest, vitest, go, cargo) | The same check, and redgreen-check covers more runners (jest); oxred adds the [verdict taxonomy](docs/verdicts.md), environment setup into the throwaway clone ([`--link`, `--python`](docs/cli.md)), [run history](docs/history.md) with `stats` and `recheck`, and [diff-level integrity findings](docs/detectors.md) |
| Mutation testing ([Stryker](https://stryker-mutator.io/), [PIT](https://pitest.org/), [mutmut](https://github.com/boxed/mutmut)) | Injects synthetic bugs into production code; the tests must kill them | oxred starts with the real revert and uses [confirmed line mutant kills](docs/verdicts.md#line-mutant-evidence) to resolve Go tests blocked by build failures |
| Diff mutation ([Reapr](https://github.com/reapr-corp/reapr), [TraceAxiom Verify](https://traceaxiom.com/verify), in development) | Scopes mutation to the PR diff: Reapr runs the project's StrykerJS/cargo-mutants config on changed lines; Verify also runs base and head and accepts only when the tests catch at least 60% of the breaks | oxred gates on the real revert, not a mutant-kill score, and has no threshold |
| LLM review bots ([CodeRabbit](https://www.coderabbit.ai/), [Devin Review](https://docs.devin.ai/work-with-devin/devin-review)) | A model reads the diff and posts review findings | oxred's pass/fail comes from the runner's structured output, never from prose |

redgreen-check is the closest prior art: it runs the same revert check for five runners, oxred for four (go, Vitest, pytest, cargo), and what oxred adds around the check is what a CI gate needs: the verdict taxonomy, environment setup into the throwaway clone, the run history that `stats` and `recheck` read, and the integrity detectors. Mutation testing asks a different question — would some test notice a synthetic bug — and Reapr and TraceAxiom Verify (in development) scope that question to the PR diff; oxred uses confirmed Go line mutant kills only for tests the revert ladder leaves inconclusive. Review bots read the diff with a model; oxred never does. What oxred does not do: it does not propose tests or fixes, it has no mutant-kill score threshold, and for jest repositories redgreen-check is the tool. The ideas oxred builds on are credited in [docs/prior-art.md](docs/prior-art.md).

## Install

```
go install github.com/anatolykoptev/oxred@latest
```

Go 1.27.4 or newer is required to build oxred. At run time you need `git`; `go` for Go repositories; `node` plus the checked repository's own `vitest` and `typescript` for TypeScript/JavaScript repositories (when the repository's TypeScript has no stable JavaScript compiler API, as TypeScript 7 does not, oxred parses with a pinned TypeScript 6 that it installs into its user cache when needed); `python3` with `pytest` for Python repositories; and `cargo` for Rust repositories.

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

For a long check, add `--progress-jsonl /absolute/private-dir/new.jsonl`.
Create an owner-private directory (mode 0700) on a trusted local filesystem first; use its resolved physical
path. The new mode-0600 file starts **before** the host lock. Each JSON line
has a sequence number, elapsed milliseconds, stage, unit and begin/end edge,
optionally a fixed variant class and a numeric exit. There are no paths,
arguments, test names, output, or environment values. A remaining begin
without an end means the interval was still open at the last observation;
a limit marker ends the stream at its cap (2,048 records / 256 KiB). A
completed run writes its actual exit if the stream is still available. Loss
or truncation of this optional stream is not a verdict. The final report and
exit code retain their normal meaning.

Use separate files for progress, report, history, locks and publication.
Path validation and exclusive file creation use normal filesystem calls. Once opened, a bounded asynchronous writer keeps progress I/O off the process/lock path. At exit the CLI waits at most 100 ms for the writer, so a stalled filesystem may leave fewer records.
Existing files, links, and non-private directories are not accepted. The ordinary history still records the original CLI arguments. Recheck
does not replay the progress option. The descriptor is not inherited by test
processes. With the native macOS sandbox enabled, the run cannot write into
the progress directory. Without a sandbox, same-user code can alter files;
never use this stream as a security or test attestation.

`oxred recheck` re-runs the PRs that were flagged after a fix push and records what became of the rest; `oxred stats` then reports how each flagged PR ended and on which attempt each came clean, and breaks the runs that gave no verdict on the change down by reason (see the [CLI reference](docs/cli.md#oxred-recheck) and [run history](docs/history.md)).

Only [`RED`](docs/verdicts.md#verdicts-and-exit-codes) exits with code 0.

On GitHub, the [composite action](docs/github-action.md) runs this check from a pull request workflow. Runs sharing a lock path give priority to waiting projects without an active slot. Oxred admits `OXRED_SLOTS` at a time (default 2); see the [CLI reference](docs/cli.md).

## Documentation

- [CLI reference](docs/cli.md) — every flag and environment variable
- [GitHub Action](docs/github-action.md) — run oxred on pull requests
- [Run history and stats](docs/history.md) — the per-run history file, `oxred stats` and `oxred recheck`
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
