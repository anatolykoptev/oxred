# CLI reference

## Synopsis

```
oxred [--repo DIR] (--pr N | --base REF --head REF) [flags]
```

`--base` and `--head` may be any commits. The check runs from `merge-base(BASE, HEAD)` to `HEAD`. `--pr N` asks `gh` for the pull request's head commit and the current tip of its base branch (not `baseRefOid`, which lags a base branch that has moved and would apply an old `.oxred/policy.toml`). The JSON summary goes to stdout, or to the file named by `--json`; the short human report goes to stderr.

## Flags

| Flag | Meaning |
|---|---|
| `--repo DIR` | git checkout or linked worktree to check (default `.`); it is never modified because oxred uses a throwaway shared clone |
| `--pr N` | pull request number; needs `gh` |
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
| `--title TEXT` | the pull request title, for the [policy stage](#policy-rules-oxredpolicytoml): title rules and exempt markers read it. `--pr` resolves it from GitHub (and rejects `--title`); a `--base`/`--head` run passes it here, and `recheck` passes the current GitHub title on every re-run, never a stored one |
| `--agent NAME` | who wrote the PR, free text (`qwen4`, `devin`, `sonnet`, `opus`, `human`): recorded in the [history](history.md) as `agent`; `stats --agent` filters on it, and `recheck` re-runs with it because it is part of the stored arguments |
| `--json FILE` | write the JSON summary there instead of stdout |
| `--publish FILE` | a path a wrapper will publish this run's report to after it finishes (repeatable); the run is refused when one names the history file. The GitHub Action passes its final JSON and text paths here |
| `--fail-on DET[,DET]` | findings that turn a `RED` into `FLAGGED` (exit 18). Default `runner_config_changed`; `none` disables; an unknown name is a usage error, and so is the advisory-only `possibly_duplicate_test` |
| `--no-p2p` | skip the merge-base PASS_TO_PASS run (PASS_TO_PASS means pre-existing tests passing at the merge-base and at head). This turns off two gates, REGRESSION and the runner-side unidentified-test check (an assertion the diff itself shows no named test owns still ends the run as `UNSUPPORTED`); the JSON says `"gates": "off: ..."` and the text report prints it |
| `--no-coverage` | skip the coverage run of the changed lines; the JSON reports `"coverage": {"supported": false, "reason": "off: --no-coverage"}` and nothing is measured |
| `--no-line-mutants` | skip mutations of changed Go production lines, including [revert-build decisions](verdicts.md#line-mutant-evidence) |
| `--loopback-port N` | under the sandbox, let test code reach this loopback port even though something on the host listens there (repeatable, comma list). By default loopback ports without a host listener are open so tests can use their own servers |
| `--no-sandbox` | run test code without `sandbox-exec` on macOS (the JSON records `sandbox: off`) |
| `--history PATH` | append a one-line record of this run to PATH (see [Run history](history.md)); default `OXRED_HISTORY`, else the OS state directory |
| `--no-history` | do not record this run |
| `--keep` | keep the run directory (clone, outputs, private HOME) and print it as `run_dir` for debugging |

## Environment

- `OXRED_LOCK` — lock file path. By default the lock lives under the user cache directory; the run slots and the FIFO ticket queue live beside it.
- `OXRED_HISTORY` — history file path (below `--history`, above the default `$XDG_STATE_HOME/oxred/history.jsonl`; on macOS without `XDG_STATE_HOME`, `~/Library/Application Support/oxred/history.jsonl`; elsewhere `~/.local/state/oxred/history.jsonl`).
- `OXRED_LOCK_WAIT` — how long to wait for an oxred run slot, as a Go duration. Default `30m`. The wait is measured from arrival, and waiters are admitted in arrival order.
- `OXRED_SLOTS` — how many runs may hold the host lock at once (integer, default `2`). Runs queue in arrival order (FIFO) beside the lock file, and the head ticket takes the first free slot (`lock.0`..`lock.N-1`, each an flock); a late starter never jumps a run that is already queued (arrival is the moment a run takes its ticket). `OXRED_SLOTS=1` reproduces the old one-run-at-a-time behaviour. A queued run holds an flock on its ticket, so the ticket of a crashed run is reaped whatever its pid has become, and a crashed holder's slot is released by the kernel; neither wedges the queue. Give every caller that shares a lock path the same `OXRED_SLOTS`, and drain runs of an older oxred before upgrading: an older binary holds the lock file itself for its whole run and is not part of the queue.

Resolving a pull request by hand:

```
gh pr view N --json baseRefName,headRefOid         # HEAD = headRefOid; BASE = the tip of baseRefName:
gh api repos/OWNER/NAME/git/ref/heads/<baseRefName>  # .object.sha; percent-escape each path segment of the name
git fetch origin <BASE> <headRefOid>                     # oxred also fetches a missing commit itself
git merge-base <BASE> <headRefOid>                         # what oxred reverts to
```

## Policy rules (`.oxred/policy.toml`)

A repository can declare mechanical paired-change rules that oxred checks as a stage of its own, so repo-policy misses surface before the LLM reviewers see the PR. The rules live in `.oxred/policy.toml`, and oxred reads them from the PR's **base** commit (`git show <base>:.oxred/policy.toml`), never the head, so a PR cannot relax its own rules. No file at base means the stage is skipped and nothing in the output changes; a file that declares only a [test wrapper](#test-wrapper) skips rule checks but still wraps tests. A file that does not parse — or a rule with a missing or duplicate `id`, an unknown `kind`, or a bad glob or regex — fails the run as `ERROR` (exit 3) before any test runs: a broken policy must not pass silently.

```toml
# .oxred/policy.toml
[[rules]]
id = "sw-bump"               # required, unique across the file
kind = "paired"              # paired | title | new_file | mode
when = "web/**"              # trigger globs: a string or an array of doublestar
                             # globs over repo-relative paths (** works); empty
                             # means every changed path
then = "sw.js"               # some changed path must match this glob too
then_line = "CACHE_VERSION"  # optional: that path's diff must also ADD a line
                             # matching this regex (a cache version bump)
exempt = "[no-sw-bump]"      # optional literal marker; present in the PR title,
                             # it skips this rule

[[rules]]
id = "title-marker"
kind = "title"               # the PR title must match pattern
when = "src/**"              # optional: the rule applies only when these globs changed
pattern = "^feat(.+)?: .+"   # regex the title must match

[[rules]]
id = "docs-front-matter"
kind = "new_file"            # an ADDED file matching when ...
when = "docs/**"
then = "docs/INDEX.md"       # ... requires this file to change too
front_matter = ["title", "updated"]  # optional: ... and the added file must carry
                                     # these keys in its leading --- YAML block

[[rules]]
id = "keep-exec"
kind = "mode"                # a changed file matching when (empty: every changed
                             # file) must not lose its executable bit
when = "scripts/**"          # (100755 → 100644 in the diff fails)
```

The stage checks the same merge-base..head diff as the tests, and its verdict is folded in after the test verdicts, so a policy failure never replaces a failing test verdict. Its results are the `policy` section of the JSON — one entry per rule: `id`, `kind`, `ok`, `files`, `message`, `exempt_hint` — plus `policy_ok`. A failed rule turns a run that flags nothing (`RED`, `NO_PROD_CHANGE`, `UNSUPPORTED`, `INCONCLUSIVE`) into `POLICY_FAIL` (exit 22); any other verdict is kept (it is already nonzero and flagging) and carries `policy_ok: false`. The history counts the failed rules (`policy_failures`), which `oxred stats` sums. The text report prints one line per failed rule, naming the files and the exempt marker.

The `front_matter` check parses the block between the leading `---` and the closing `---` as a YAML mapping and checks its top-level keys; a block that is not closed, not valid YAML or not a mapping has no keys. The keys are read from the parsed node tree: a duplicate key counts once and a `<<` merge key is a key of its own, not expanded. The `mode` rule follows renames (the destination path is what `when` scopes), and a rule field its kind does not read (`then_line` outside `paired`, say) is a config error.

Title rules and exempt markers need the PR title: `--pr` resolves it from GitHub, `recheck` passes the current title on its re-runs, and a `--base`/`--head` run gives it with `--title`. Without one, title rules are skipped — reported `ok` with a message — and exempt markers never apply.

### Test wrapper

For tests that skip without a database, put this top-level key in `.oxred/policy.toml` before any `[[rules]]` tables. Rules are optional.

```toml
test_wrapper = ["scripts/with-test-db.sh"]
```

The first element names a regular file relative to the repository root. Use a clean slash-separated path without `.` or `..` components. Both the declaration and the file come from the **base commit**, even for head runs. If either is absent there, oxred runs tests directly. A symlink, directory, invalid declaration or Git read failure is an error.

Oxred stages an executable copy once in the run's private output directory. Use a self-contained script with a shebang. Its working directory is the runner's usual directory (for Go, the module root). Files read from the checkout can change between variants. Avoid sourcing helpers from the checkout or locating files relative to the staged script.

Any further array elements are literal arguments. Oxred appends the resolved test command and its arguments without shell expansion. After consuming its own arguments, the wrapper should export the disposable database's DSN, run `"$@"`, clean up and return the command's exit status. Preserve stdout and fd 3 for runner reports. Keep credentials out of config and logs.

The wrapper runs once per test command, including base, head, retries, reverts, mutants and coverage for Go, pytest, Vitest and Rust. Parsers and toolchain probes run directly. Setup counts toward the command timeout. A fresh database per invocation keeps writes from influencing repeat runs. A command wrapper can tear down its database as soon as its child exits, so oxred cannot reuse that child's environment for later variants.

With the macOS sandbox active, the wrapper and tests share its restrictions. They can use a Unix socket inside the run directory or start a server on an unused loopback port when the host listener inventory is complete. Otherwise only explicit `--loopback-port` entries are available. The sandbox blocks the host Docker socket. These restrictions do not apply on Linux or with `--no-sandbox`. For container-backed tests, provision a disposable database outside oxred and pass `--loopback-port N` for only its published loopback port. All test code can reach that port. Give each invocation a fresh database or schema on that server.

## `oxred stats`

```
oxred stats [--history PATH] [--since DATE] [--repo R] [--agent NAME] [--pr OWNER/NAME#N] [--json] [--import DIR] [--import-owner OWNER]
```

Reads the [run history](history.md) and answers how often oxred is useful: how many runs flagged a problem, and what became of each flagged PR. `--since` takes `YYYY-MM-DD` or RFC 3339; `--repo` takes `owner/name` (a bare name takes `--import-owner`); `--agent` keeps the PRs whose runs carry that `--agent` (`unspecified` for runs without one); `--json` prints the same numbers as JSON. The three filters apply to every number below. `--import DIR` first backfills the history from the summary files in DIR (what `--json FILE` wrote), skipping runs already recorded; `--import` requires `--import-owner OWNER`; without `--import` a bare name in `--repo` and older records still default to the `origin` owner. See [Run history](history.md#repo-identity).

The output has, in order: the totals, a one-line trend (runs/flagged/fixed per ISO week for the last 8 calendar ISO weeks, zero-filled, ending in the current week; `trend` in the JSON), then these blocks.

**Runs without a verdict** (`by_reason`, `non_verdicts`): every run that is not `RED`, counted by reason class and grouped by kind, so an environment failure reads apart from a limit of oxred ([classes](history.md#runs-without-a-verdict-on-the-change)).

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

A state record is written when the PR's newest one differs in head, PR state, source or close time, so a repeat lookup writes nothing and a close time filled in later is recorded; a reopened PR or a later push is looked up and recorded again. For a merged or closed PR whose head is unchanged, the `outcome` record is still written once after an earlier `observation` of that head (its source differs); repeating the same outcome lookup writes nothing. A run recorded before `args` existed is skipped with that reason, and so is one whose stored checkout belongs to another repository than the PR's. The re-run rebuilds the stored flags: cwd-relative paths (`--holdout`, `--link` sources) resolve against the stored `cwd`, the checkout, history file, base and head are set by recheck, `--python` is replayed as given (a relative interpreter is resolved inside the clone, as in the original run), and anything after a `--` is dropped. `--max N` (default 3) caps the re-runs of one call, run one after another; the rest are listed as deferred. PRs are taken in order of their last recheck attempt, oldest and never-attempted first, so a PR whose replay keeps failing does not hold the slots every call. Each PR's lookups run under their own 2-minute deadline; a PR whose lookup fails is listed with a `gh:` reason, counted in `lookup_failed` and named in a stderr warning, and does not stop the PRs after it. A PR run with `--pr` is recorded under the repository `gh` resolved it against (which can be an upstream, not the checkout's origin); `recheck` skips a run whose checkout belongs to another repository than that. `--dry-run` prints the plan and writes nothing. There is no daemon: an orchestrator calls `oxred recheck` on its tick.

Exit codes: `0` on success (whatever the re-runs found), `2` for bad flags, `21` (`GH_UNAVAILABLE`) when `gh` is missing or not authenticated.
