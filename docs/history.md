# Run history and stats

Every run appends one JSON line to a history file, so you can see over time how often oxred flags a problem. The file is append-only JSONL: one self-contained record per line, readable with `jq`, safe to concatenate.

## Where it lives

`--history PATH`, else `OXRED_HISTORY`, else `$XDG_STATE_HOME/oxred/history.jsonl`; without `XDG_STATE_HOME`, `~/Library/Application Support/oxred/history.jsonl` on macOS and `~/.local/state/oxred/history.jsonl` elsewhere. `--no-history` turns it off for a run. The file is created `0600` in a `0700` directory because it names the repositories you check.

Each record is written with a single `O_APPEND` write, so concurrent runs do not interleave inside a line. If the write fails, oxred prints one warning to stderr; the verdict and the exit code are unchanged. Runs rejected for bad arguments (`USAGE`) are not recorded; a run that failed after starting (`ERROR`) is.

## Record

| Field | Meaning |
|---|---|
| `v` | record format version (`1`) |
| `ts` | UTC time the run finished, RFC 3339 |
| `version` | oxred module version, `devel` for an unversioned build, `import` for backfilled records |
| `source` | `import` for backfilled records, absent otherwise |
| `repo` | the checkout's `origin` remote as `owner/name`; the directory's base name when there is no usable remote |
| `pr` | the `--pr` number, absent for `--base/--head` runs |
| `base`, `head`, `merge_base` | commit SHAs |
| `adapters` | languages/runners involved |
| `verdict`, `exit_code` | as in [verdicts](verdicts.md) |
| `tests`, `tests_by_verdict` | number of diff-derived tests and their per-test verdicts (the failure classes) |
| `coverage_covered`, `coverage_total`, `uncovered_lines` | changed production lines run by the diff-derived tests, and how many are not |
| `line_mutants_tried`, `line_mutants_survived` | the review-only line mutant pass |
| `findings` | detector name to hit count |
| `duration_s` | wall time of the run |

Zero-valued counters are omitted.

## What "flagged a problem" means

A run flagged a problem when its verdict is anything except `RED`, `NO_PROD_CHANGE`, `UNSUPPORTED`, `INCONCLUSIVE`, `USAGE` and `ERROR`: `NOT_RED`, `PARTIAL`, `BUILD_ONLY`, `HEAD_FAILS`, `NO_TESTS`, `HOLDOUT_FAILS`, `REGRESSION`, `FLAGGED`. The code derives the set from the verdict table: every verdict in the table flags a problem unless it is listed in `notFlagging` (`stats.go`), so a new verdict counts as flagging until someone decides otherwise. `USAGE` and `ERROR` are tool outcomes, not findings about the change, which is the one place this goes beyond the four named non-flagging verdicts.

For a pull request with several runs (same repo and `pr`, ordered by time), `stats` counts it as fixed after oxred complained when a run with a flagging verdict is followed by a later `RED` run. Runs without `--pr` are not followed.

## `oxred stats`

See [CLI reference](cli.md#oxred-stats). Plain tables go to stdout; `--json` prints `runs`, `flagged_runs`, `flagged_pct`, `by_verdict`, `by_repo`, `by_week` and a `prs` object (`distinct`, `with_several_runs`, `ever_flagged`, `flagged_then_red`). Lines that are not valid records are skipped and counted in `skipped_lines`.

## Backfill

`oxred stats --import DIR` appends one record per summary file (the `--json FILE` output) in DIR that is not already in the history. The summary holds only a checkout path, so the repo and PR number are read from a file name of the form `<repo>-<pr>.json` (the shape `oxred` review lanes write), the time is the file's modification time, and `version` is `import`. Imported repos therefore carry a bare name, while live runs carry `owner/name`; `stats --repo NAME` matches both. Duplicates are recognised by (repo, pr, head SHA) and skipped.
