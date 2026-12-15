# Run history and stats

Every run appends one JSON line to a history file, so you can see over time how often oxred flags a problem. The file is append-only JSONL: one self-contained record per line, readable with `jq`, safe to concatenate.

## Where it lives

`--history PATH`, else `OXRED_HISTORY`, else `$XDG_STATE_HOME/oxred/history.jsonl`; without `XDG_STATE_HOME`, `~/Library/Application Support/oxred/history.jsonl` on macOS and `~/.local/state/oxred/history.jsonl` elsewhere. `--no-history` turns it off for a run. Timestamps keep sub-second precision and `stats` orders by instant. The file is created `0600` in a `0700` directory because it names the repositories you check.

Each record is written with a single `O_APPEND` write under an advisory lock (`flock`), so concurrent runs and imports do not interleave inside a line. If the file does not end in a newline (an earlier write cut short by a full disk), the next append starts with one, and the cut-off fragment is counted as a skipped line by `stats`. `--json` may not name the history file (a usage error), because oxred truncates its `--json` file. If the write fails, oxred prints one warning to stderr; the verdict and the exit code are unchanged. Runs rejected for bad arguments (`USAGE`) are not recorded; a run that failed after starting (`ERROR`) is.

## Record

| Field | Meaning |
|---|---|
| `v` | record format version (`2`; `1` rows, written before the reason existed, are read as before) |
| `ts` | UTC time in RFC 3339. For an attempt, this is the dispatch time. For a run, it is the finish time. |
| `version` | oxred module version, `devel` for an unversioned build, `import` for backfilled records |
| `source` | `import` for backfilled records, `observation` or `outcome` for the state records `recheck` appends, `attempt` for a replay dispatch (no `args`; it moves the PR's attempt time even when the replay writes no run of its own, and `stats` excludes it from the run count), absent otherwise |
| `repo` | the checkout's `origin` remote as `owner/name`; the directory's base name when there is no usable remote |
| `pr` | the `--pr` number, absent for `--base/--head` runs |
| `base`, `head`, `merge_base` | commit SHAs |
| `adapters` | languages/runners involved |
| `verdict`, `exit_code` | as in [verdicts](verdicts.md). An attempt records an empty verdict and exit code zero as placeholders for a dispatch with no replay result. |
| `tests`, `tests_by_verdict` | number of diff-derived tests and their per-test verdicts (the failure classes) |
| `coverage_covered`, `coverage_total`, `uncovered_lines` | changed production lines run by the diff-derived tests, and how many are not |
| `line_mutants_tried`, `line_mutants_survived` | the review-only line mutant pass |
| `policy_failures` | number of `.oxred/policy.toml` rules that failed; absent when the policy stage did not run or every rule passed |
| `reason_class` | for every run that is not `RED`: what the verdict rests on, one of `env_setup`, `tool_unsupported_tests`, `revert_build`, `head_tests_fail`, `head_build_error`, `canceled`, `internal`, `judged`, `nothing_to_judge` (see [verdicts](verdicts.md#json-shape)); absent on `RED` runs and on version 1 rows |
| `reason` | oxred's own one-line account of the run, cut to 240 characters: fixed text, counts and repository identifiers (test IDs, policy rule ids, argv names), and nothing a runner, a remote or an error printed. A run with a verdict stores its fixed note (a `HEAD_FAILS` adds the first failing test's ID and how it failed: `fails`, `errors` or `flaky`); an environment gap stores a fixed line (`vitest is not installed in the clone: pass --link node_modules`) in place of the report's longer reason. An `ERROR` stores the phase it ended in (`internal error during policy`, `canceled during execute`), or for an environment error a fixed line such as `--link source missing: node_modules`. The report's own `reason` and `error` keep the full text. In the code the stored field is a closed type, so free report text cannot be assigned to it. Home directories and the checkout path are shortened to `~` and `.` |
| `findings` | detector name to hit count |
| `duration_s` | wall time of the run |
| `repo_dir` | absolute path of the checkout the run used |
| `cwd` | the working directory of the run; relative flag values resolve against it on replay |
| `args` | the run's argv after the binary name, verbatim, so `recheck` can run it again; records without it cannot be re-run. oxred takes no secret as an argument (a test over the flag set keeps it so) |
| `trigger` | `manual` (a run someone started) or `recheck` |
| `prev_head` | on a `recheck` run, the head of the run it follows |
| `agent` | the `--agent` of the run; absent when not given |
| `pr_state`, `pr_closed_at` | state records only: `open`, `merged` or `closed`, and when it closed |

A state record (`source: observation` for what GitHub reported, `outcome` for a merged or closed PR whose head did not move) is the same record type: `verdict` is the last conclusive run's verdict, `head` the head GitHub reported, and `trigger` is `recheck`. It is not a run and `stats` does not count it as one. Every run flag has a classification in `runFlagClass` (`replay.go`) saying how its stored value is replayed; a test fails when a flag lacks one, so no flag can put a secret in `args` unnoticed.

Zero-valued counters are omitted.

## What "flagged a problem" means

A run flagged a problem when its verdict is one of the [verdicts](verdicts.md#verdicts-and-exit-codes) that reports something about the change. In code, every verdict in the exit-code table (`exitCodes`, `core.go`) flags a problem unless it is listed in `notFlagging` (`stats.go`): the passing verdict, the verdicts with nothing for oxred to judge, the inconclusive one, and the two tool outcomes (`USAGE`, `ERROR`). A new verdict therefore counts as flagging until someone lists it there. `oxred stats` prints a FLAGS column per verdict, which is the current answer.

For a pull request with several runs (same repo and `pr`, ordered by time), `stats` counts it as fixed after oxred complained when a run with a flagging verdict is followed by a later `RED` run. Runs without `--pr` are not followed.

## `oxred stats`

See [CLI reference](cli.md#oxred-stats). Plain tables go to stdout; `--json` prints `runs`, `flagged_runs`, `flagged_pct`, `by_reason`, `non_verdicts`, `policy_failures` (the summed `.oxred/policy.toml` rule failures of the filtered runs, absent when none), `by_verdict`, `by_repo`, `by_week` (with `fixed`), `trend`, a `prs` object (`distinct`, `with_several_runs`, `ever_flagged`, `flagged_then_red`), `outcomes`, `attempts` and `by_agent`. Lines that are not valid records are skipped and counted in `skipped_lines`.

## Runs without a verdict on the change

A run that ends `ERROR`, `UNSUPPORTED` or `INCONCLUSIVE` (and some `HEAD_FAILS`) says nothing about the change's tests, and the verdict alone does not say whose problem it is. `stats` therefore counts every run that is not `RED` by `reason_class` (`by_reason`: class, `kind`, runs) and prints the classes grouped by kind, the first five kinds being the runs without a verdict on the change (`non_verdicts`):

| Kind | Classes | Whose to fix |
|---|---|---|
| `environment` | `env_setup` | the caller: a missing `--link`, an unreachable PR or commit |
| `caller` | `canceled` | the caller stopped the run, often while it waited on the host lock |
| `tool_limit` | `tool_unsupported_tests`, `revert_build` | oxred's own limits |
| `tool_bug` | `internal` | oxred |
| `unknown` | `unrecorded` | a version 1 row whose verdict does not fix the class (`ERROR`, `INCONCLUSIVE`, `HEAD_FAILS`); `UNSUPPORTED` and the findings are classed from the verdict |
| `change` | `head_tests_fail`, `head_build_error`, `judged` | the change |
| `none` | `nothing_to_judge` | nothing to judge |

## Repo identity

One resolver (`canonRepo`) is used for import dedup, grouping and `--repo`: the lower-case `owner/name`. `--import` requires `--import-owner OWNER` for the bare names in imported summaries; without `--import` a bare name in `--repo` and older records still default to the owner of the current directory's `origin` remote, and with neither it stays bare, so `acme/widget` and `widget` are different repos. `--repo` goes through the same resolver, so `--repo widget` and `--repo acme/widget` select the same runs.

## Backfill

`oxred stats --import DIR --import-owner OWNER` appends one record per summary file (the `--json FILE` output) in DIR that is not already in the history. The summary holds only a checkout path, so the repo and PR number are read from a file name of the form `<repo>-<pr>.json` (the shape the review lanes write), the repo takes the owner above, the time is the file's modification time, and `version` is `import`. Duplicates are recognised by (repo, pr, head SHA) and skipped; the check and the appends run under the history lock, so overlapping imports cannot both add a run. The command prints the owner it used.
