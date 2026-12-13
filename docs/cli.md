# CLI reference

## Synopsis

```
oxred [--repo DIR] (--pr N | --base REF --head REF) [flags]
```

`--base` and `--head` may be any commits. The check runs from `merge-base(BASE, HEAD)` to `HEAD`. `--pr N` asks `gh` for the pull request's base and head commits. The JSON summary goes to stdout, or to the file named by `--json`; the short human report goes to stderr.

## Flags

| Flag | Meaning |
|---|---|
| `--repo DIR` | git checkout or linked worktree to check (default `.`); it is never modified because oxred uses a throwaway shared clone |
| `--pr N` | pull request number; needs `gh` |
| `--title TEXT` | the PR title for the policy stage's title rule and exempt markers; default: resolved from `gh` with `--pr N` (the composite action passes the event's title) |
| `--base REF` | base revision |
| `--head REF` | head revision |
| `--prod PATH` | narrow the production set to these files/directories (repeatable). Default: every changed file that is not test-side or kept |
| `--link NAME[=SRC]` | copy `SRC` (default `REPO/NAME`) into the throwaway clone: `node_modules`, `.venv`. An APFS clone or reflink where the filesystem has one, so it is cheap; test code cannot write into the source. A copied virtualenv has its editable-install paths repointed at the clone |
| `--holdout DIR` | held-out test files laid out like the repository (`DIR/tests/test_x.py`); copied in at head only; all must pass both head runs |
| `--exempt ID` | exempt a diff-derived test from the RED requirement (repeatable; echoed in the JSON). An exempt test still must pass at head |
| `--python PATH` | interpreter for pytest (default: `.venv/bin/python` inside the clone, else the repository's own `.venv/bin/python`, else `python3`) |
| `--js-root DIR` | repository-relative directory where Vitest runs (default `.`) |
| `--vitest-arg ARG` | extra argument for `vitest run` (repeatable) |
| `--go-tags TAGS` | build tags for `go test` |
| `--timeout D` | timeout per test command (default 10m): SIGTERM to the whole process group, SIGKILL 30 s later |
| `--max-mutants N` | cap on single-unit reverts in the last fallback and, separately, on the line mutants of the changed Go lines (default 16; each pass capped separately) |
| `--agent NAME` | who wrote the PR, free text (`qwen4`, `devin`, `sonnet`, `opus`, `human`): recorded in the [history](history.md) as `agent`; `stats --agent` filters on it, and `recheck` re-runs with it because it is part of the stored arguments |
| `--json FILE` | write the JSON summary there instead of stdout |
| `--fail-on DET[,DET]` | findings that turn a `RED` into `FLAGGED` (exit 18). Default `runner_config_changed`; `none` disables; an unknown name is a usage error, and so is the advisory-only `possibly_duplicate_test` |
| `--no-p2p` | skip the merge-base PASS_TO_PASS run (PASS_TO_PASS means pre-existing tests passing at the merge-base and at head). This turns off two gates, REGRESSION and the unidentified-test check; the JSON says `"gates": "off: ..."` and the text report prints it |
| `--no-coverage` | skip the coverage run of the changed lines; the JSON reports `"coverage": {"supported": false, "reason": "off: --no-coverage"}` and nothing is measured |
| `--no-line-mutants` | skip the review-only line mutant pass of the changed Go production lines |
| `--loopback-port N` | under the sandbox, let test code reach this loopback port even though something on the host listens there (repeatable, comma list). By default loopback ports without a host listener are open so tests can use their own servers |
| `--no-sandbox` | run test code without `sandbox-exec` on macOS (the JSON records `sandbox: off`) |
| `--history PATH` | append a one-line record of this run to PATH (see [Run history](history.md)); default `OXRED_HISTORY`, else the OS state directory |
| `--no-history` | do not record this run |
| `--keep` | keep the run directory (clone, outputs, private HOME) and print it as `run_dir` for debugging |

## Environment

- `OXRED_LOCK` — lock file path. By default the lock lives under the user cache directory.
- `OXRED_HISTORY` — history file path (below `--history`, above the default `$XDG_STATE_HOME/oxred/history.jsonl`; on macOS without `XDG_STATE_HOME`, `~/Library/Application Support/oxred/history.jsonl`; elsewhere `~/.local/state/oxred/history.jsonl`).
- `OXRED_LOCK_WAIT` — how long to wait for another oxred run, as a Go duration. Default `30m`.

Resolving a pull request by hand:

```
gh pr view N --json baseRefOid,headRefOid          # BASE = baseRefOid, HEAD = headRefOid
git fetch origin <baseRefOid> <headRefOid>         # oxred also fetches a missing commit itself
git merge-base <baseRefOid> <headRefOid>           # what oxred reverts to
```

## Policy rules

A repository may declare mechanical paired-change rules in `.oxred/policy.toml`, checked after the test stage so repo-policy misses are caught before the LLM reviewers ever see the diff. The file is read from the PR's **base** commit (`git show <base>:.oxred/policy.toml`), never from head, so a pull request cannot relax its own rules by rewriting the config at head. No such file at base: the stage is skipped and nothing in the report changes. A config that does not parse or validate is an `ERROR` (exit 3), never a silent skip.

The stage runs on the same base and head as the test stage (merge-base..head) and needs no runner: its checks are the diff, the file modes and the PR title. It runs only when the test stage ran: a change with no diff-derived tests to run (the `NO_TESTS` and `UNSUPPORTED` early returns) is not policy-checked. Every rule has an `id` and a `kind`; `when`/`then` take a glob or a list of globs (doublestar semantics: `**` crosses `/`, `*` does not — `web/**` matches every file under `web/`, a literal `sw.js` matches that one path); the optional `exempt` is a literal marker that, when present in the PR title, skips that rule (the hint is echoed in the JSON as `exempt_hint` and printed with every failed rule).

```toml
# .oxred/policy.toml

# A web change must bump the service worker's cache, on a line that names it.
[[rule]]
id = "sw-cache-bump"
kind = "paired"
when = ["web/**", "src/app/**"]
then = ["public/sw.js"]
then_line = 'CACHE_VERSION\s*=\s*"v\d+"'
exempt = "[no-sw-bump]"

# PR titles follow Conventional Commits, when production code changes.
[[rule]]
id = "title-conventional"
kind = "title"
when = ["src/**"]
pattern = '^(feat|fix|chore|docs|refactor|test|perf|build|ci)(\([a-z0-9-]+\))?!?: .+'
exempt = "[no-title-rule]"

# A new plan document must enter the index, with front matter.
[[rule]]
id = "plan-doc"
kind = "new_file"
when = ["docs/plans/**"]
then = ["docs/INDEX.md"]
front_matter = ["title", "status"]

# Helper scripts keep their executable bit.
[[rule]]
id = "keep-exec"
kind = "mode"
when = ["scripts/**"]
```

| Kind | Checks |
|---|---|
| `paired` | a changed path matching a `when` glob requires some changed path to match a `then` glob; `then_line` (regex) must match an **added** line of the `then` path's diff (a cache version bump) |
| `title` | the PR title must match `pattern` (regex); with `when`, only when a `when` glob changed |
| `new_file` | an **added** file matching `when` requires the `then` paths to change too, and must carry the `front_matter` keys in its leading YAML front-matter block (`---`-delimited) |
| `mode` | a changed file matching `when` (default: every changed file) must not lose its executable bit (`100755 => 100644` in `git diff --summary`) |

The PR title comes from `--pr N` (`gh`) or `--title TEXT`. A run with neither has no title: `title` rules report as skipped and exempt markers cannot fire; the composite action passes the event's title.

A failed rule makes the run's verdict `POLICY_FAIL` (exit 22) when the test verdict flags nothing (`RED` and the nothing-to-judge verdicts). A verdict that already flags a problem (`NOT_RED`, `PARTIAL`, ...) is **kept** — `POLICY_FAIL` never hides a worse test verdict — and the failure is additive: `"policy_ok": false`, the `policy` section in the JSON (every rule's `{id, kind, ok, files, message, exempt_hint}`, in config order), and `policy_failures` in the [history](history.md), which `stats` counts as `policy_failed_runs`. The text report prints one line per failed rule naming the files and the exempt marker.

## `oxred stats`

```
oxred stats [--history PATH] [--since DATE] [--repo R] [--agent NAME] [--pr OWNER/NAME#N] [--json] [--import DIR] [--import-owner OWNER]
```

Reads the [run history](history.md) and answers how often oxred is useful: how many runs flagged a problem, and what became of each flagged PR. `--since` takes `YYYY-MM-DD` or RFC 3339; `--repo` takes `owner/name` (a bare name takes `--import-owner`); `--agent` keeps the PRs whose runs carry that `--agent` (`unspecified` for runs without one); `--json` prints the same numbers as JSON. The three filters apply to every number below. `--import DIR` first backfills the history from the summary files in DIR (what `--json FILE` wrote), skipping runs already recorded; `--import-owner OWNER` is the owner given to bare repo names (default: the owner of the current directory's `origin`). See [Run history](history.md#repo-identity).

The output has, in order: the totals, the policy-failure count (`policy_failed_runs` in the JSON: runs whose policy stage failed at least one rule), a one-line trend (runs/flagged/fixed per ISO week for the last 8 calendar ISO weeks, zero-filled, ending in the current week; `trend` in the JSON), then these blocks.

**Outcomes of flagged PRs** (`outcomes`): each PR that was flagged at least once is in exactly one row.

| Row | Meaning |
|---|---|
| `fixed` | a later run on a new head did not flag a problem (not `ERROR` or `USAGE`, which judge nothing) |
| `still flagged after fix push` | a later run on a new head still flags a problem |
| `merged as flagged` | an outcome record says merged, and no later clean run exists |
| `closed` | an outcome record says closed |
| `new head, rerun pending` | `recheck` saw a head that no conclusive run has judged yet (the re-run was deferred by `--max` or did not finish); the PR's state says nothing about that head |
| `open, no new push` | `recheck` observed the PR open on GitHub with no new head |
| `not followed` | `recheck` has not observed the PR yet, or the run stored no arguments (it predates `recheck`) |

Only conclusive runs move a PR between rows: an `ERROR` run is neither a finding nor a fix, and a clean run on a head that was already flagged is not a fix push and does not clear the flag (flagged on A, clean again on A, clean on B is fixed at B). `median_fix_seconds` is the median time from a fixed PR's first flag to the run that fixed it.

**Attempts** (`attempts`, per agent in `by_agent`): per PR, runs on distinct heads are numbered 1, 2, 3, ... in time order, and a run repeated on the same head is not a new attempt. The table says how many PRs came clean (a run that does not flag a problem) on attempt 1, 2, 3 and 4 or more (`3+` in the per-agent table), how many have not come clean yet, and the mean attempts to clean over those that did. A PR's agent is the first `--agent` seen on its runs. This is the model-effectiveness view.

**One PR** (`--pr owner/name#N`): prints only that PR's timeline, one line per run in time order (timestamp, attempt number, agent, `head[:7]`, trigger `manual` or `recheck`, verdict, tests by verdict), the outcome records, and its outcome row; with `--json`, the same as `timeline` and `outcome`.

## `oxred recheck`

```
oxred recheck [--history PATH] [--since DATE] [--repo R] [--max N] [--dry-run] [--json]
```

Follows the PRs whose latest conclusive run (not `ERROR`) flagged a problem, so that `stats` can say what happened to each; a failed re-run is retried on the next call. For every such PR it asks `gh pr view N -R owner/name --json state,headRefOid,baseRefOid,mergedAt,closedAt` once, records what it saw, and acts on the answer:

| What GitHub says | What recheck does |
|---|---|
| head unchanged, PR open | records an `observation` (state `open`); "waiting for a fix push" |
| head changed (open, merged or closed) | re-runs oxred in the stored `repo_dir` with the stored flags, pinned to the base and head just resolved (the run does no second lookup), and records it under the planned repo and PR with `trigger: recheck` and `prev_head` |
| merged or closed, head unchanged | appends an `outcome` record (`pr_state`, `pr_closed_at`) |

A state record is written only when the PR's newest one differs in head or state, so a repeat lookup writes nothing; a reopened PR or a later push is looked up and recorded again. A run recorded before `args` existed is skipped with that reason, and so is one whose stored checkout belongs to another repository than the PR's. The re-run rebuilds the stored flags: cwd-relative paths (`--holdout`, `--link` sources) resolve against the stored `cwd`, the checkout, history file, base and head are set by recheck, `--python` is replayed as given (a relative interpreter is resolved inside the clone, as in the original run), and anything after a `--` is dropped. `--max N` (default 3) caps the re-runs of one call, run one after another; the rest are listed as deferred. PRs are taken in order of their last recheck attempt, oldest and never-attempted first, so a PR whose replay keeps failing does not hold the slots every call. Each PR's lookups run under their own 2-minute deadline; a PR whose lookup fails is listed with a `gh:` reason, counted in `lookup_failed` and named in a stderr warning, and does not stop the PRs after it. A PR run with `--pr` is recorded under the repository `gh` resolved it against (which can be an upstream, not the checkout's origin); `recheck` skips a run whose checkout belongs to another repository than that. `--dry-run` prints the plan and writes nothing. There is no daemon: an orchestrator calls `oxred recheck` on its tick.

Exit codes: `0` on success (whatever the re-runs found), `2` for bad flags, `21` (`GH_UNAVAILABLE`) when `gh` is missing or not authenticated.
