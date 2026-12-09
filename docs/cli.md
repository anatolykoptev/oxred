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

## `oxred stats`

```
oxred stats [--history PATH] [--since DATE] [--repo R] [--json] [--import DIR] [--import-owner OWNER]
```

Reads the [run history](history.md) and prints runs per verdict, per repo and per ISO week, how many runs flagged a problem, and how many pull requests went from a flagged verdict to `RED` in a later run. `--since` takes `YYYY-MM-DD` or RFC 3339; `--repo` takes `owner/name` (a bare name takes `--import-owner`); `--json` prints the same numbers as JSON. `--import DIR` first backfills the history from the summary files in DIR (what `--json FILE` wrote), skipping runs already recorded; `--import-owner OWNER` is the owner given to bare repo names (default: the owner of the current directory's `origin`). See [Run history](history.md#repo-identity).
