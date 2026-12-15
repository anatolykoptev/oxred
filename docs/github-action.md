# GitHub Action

The composite action at the repository root runs oxred on a pull request: it installs oxred, runs the check on the PR's base and head commits, appends the text report to the job summary, uploads the JSON summary as an artifact, and fails the job when the verdict is in `fail-on`.

## Usage

The caller's workflow sets up Go and the project's language toolchain; the action installs oxred only. Copy-paste workflow:

```yaml
name: oxred

on: pull_request

permissions:
  contents: read

jobs:
  oxred:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0 # the action needs both the PR base and head commits
          persist-credentials: false
      - uses: actions/setup-go@v7
        with:
          go-version: '1.27' # oxred needs Go 1.27.4 or newer to build
      - uses: anatolykoptev/oxred@main # pin to a release tag once one ships the action
```

For TypeScript/JavaScript and Python repositories the workflow also sets up the project's toolchain and links the install into oxred's throwaway clone with `args`, so the clone runs against the dependencies the checkout has:

```yaml
      - uses: actions/setup-node@v6
        with:
          node-version: '22'
      - run: npm ci
      - uses: anatolykoptev/oxred@main # pin to a release tag once one ships the action
        with:
          args: --link node_modules
```

Python: set up Python and the project's venv (or pass `--python PATH`), then `args: --link .venv`. The adapters and their runtime requirements are in the [install section of the README](../README.md#install) and the [CLI reference](cli.md#flags).

## Inputs

| Input | Default | Meaning |
|---|---|---|
| `base` | the PR's base commit from the event | The base revision to check: any commit. oxred compares `merge-base(base, head)` with `head`. The self-test workflow passes its scripted fixture commits. |
| `head` | the PR's head commit from the event | The head revision to check: any commit. |
| `version` | the ref the workflow pinned the action to, else the latest release | The oxred version to install: any ref `go install github.com/anatolykoptev/oxred@REF` accepts — a release tag (`v0.3.0`), a commit SHA, or `latest`. |
| `args` | (empty) | Extra oxred flags, word-split on whitespace and passed through verbatim (e.g. `--link node_modules --agent human`). A flag value containing whitespace is not supported. The action owns `--repo`, `--base`, `--head`, `--json` and `--publish`: do not pass them here. |
| `fail-on` | every verdict that flags a problem (the exact list is the default in [action.yml](../action.yml)) | Comma-separated [verdicts](verdicts.md) that fail the job. `NO_TESTS`, `UNSUPPORTED`, `INCONCLUSIVE` and `NO_PROD_CHANGE` (nothing oxred can judge, as on a docs-only pull request) do not fail it; add them to make them. `none` fails on no verdict. `ERROR`, `USAGE` and a run that wrote no readable verdict always fail the job whatever this list says: oxred could not judge, and a tool failure is not a passing check. |
| `json-path` | `oxred-report.json` | Where oxred writes its JSON summary, relative to the workspace: a plain file path with no glob characters, never the `--history` file. |
| `artifact-name` | the JSON file's name without its extension | The name of the uploaded JSON-report artifact (no leading or trailing whitespace); the effective name, this input or the default, must be unique within a workflow run. A caller that feeds `oxred stats --import` from the artifact sets `oxred-${{ github.event.pull_request.number }}` and drops its own upload step, which would otherwise fail with HTTP 409 on the duplicate name. |

## Outputs

| Output | Meaning |
|---|---|
| `verdict` | The run's verdict ([verdicts](verdicts.md)); empty when oxred wrote none. |
| `path-error` | Diagnostic when the action rejects a glob in `json-path`. |
| `exit-code` | oxred's exit code ([verdicts](verdicts.md)); 0 is `RED`. |

## What the action runs

```
oxred --repo $GITHUB_WORKSPACE --base <base> --head <head> --json <private-report> \
  --publish <json-path> --publish <text-path> <args>
```

- `base` and `head` default to `github.event.pull_request.base.sha` and `github.event.pull_request.head.sha`, so the action needs a `pull_request` event and a checkout with `fetch-depth: 0` so both commits exist in the workspace; with neither the inputs nor the event providing them, it fails with a usage error.
- oxred resolves the history file itself (the `--history` flag in any spelling, `OXRED_HISTORY`, or the OS default) and refuses the run when either `--publish` path names it. The action therefore never copies a report over the history; `--no-history` turns the history off and the check with it. With an older CLI lacking `--publish`, the action can only create new report files. Use fresh destinations or upgrade the CLI.
- Report destinations must be distinct regular files. Symbolic links are refused. The text report (oxred's stderr) is appended to the job summary, fenced, and written beside the JSON report as `<json-path without its extension>.txt`.
- The action passes `--title` from `github.event.pull_request.title` when the event has one and the installed CLI supports the flag, so the policy stage's title rules and exempt markers ([cli.md#policy-rules-oxredpolicytoml](cli.md#policy-rules-oxredpolicytoml)) read the PR title; a push event has no title, and the title rules then report as skipped.
- The JSON summary is uploaded as an artifact named after the JSON file's basename without `.json` (`oxred-report` by default), or under `artifact-name` when that input is set. A workflow that runs the action more than once gives each run a different effective artifact name: a different `artifact-name`, or `json-path` values whose basenames differ once a trailing `.json` is removed (`first/report` and `second/report.json` both give `report`, and so does the same file name in two directories). Artifact names must be unique in a workflow run.
- The job fails when the verdict is in `fail-on`, and always on `ERROR`/`USAGE`. The verdict is read from the run's JSON with `jq` (preinstalled on GitHub-hosted runners); oxred writes its report to a private temporary file that is copied to `json-path` after the run, so a report left at `json-path` by an earlier run is never read, and a run that writes no readable verdict fails the job.
- oxred never modifies the checkout: it runs in a throwaway shared clone ([safety](safety.md)). Its macOS sandbox (`sandbox-exec`) does not apply on GitHub-hosted Linux runners; the JSON records `sandbox: off` there.

## Version resolution

The `version` input wins. When it is empty, the action installs the ref the workflow pinned it to (`github.action_ref`: a full release tag such as `v0.3.0`, or a commit SHA), and the latest release (`go install ...@latest`) when the action is referenced by a major tag, a branch, or as `./`. Pin the action to a full release tag (`uses: anatolykoptev/oxred@v0.3.0`) and leave `version` empty to run exactly that version; set `version` to run a different one.

## Self-test

[.github/workflows/action-selftest.yml](../.github/workflows/action-selftest.yml) runs this action on the fixture module in [action-selftest/](../action-selftest/), passing the `base`/`head` inputs its scripted commit pair uses. The workflow scripts a base/head commit pair inside the job: one head adds a behaviour change to the fixture's `Add` with a test that fails on the reverted code (expected verdict `RED`), the other commutes `Add`'s operands so no test notices (expected verdict `NOT_RED`: the default `fail-on` must fail the job, and `fail-on: none` must let it pass with the `verdict` and `exit-code` outputs set). The default `version` resolution is not exercised there: every call passes `version` explicitly. The fixture module lives in `action-selftest/`, not under `testdata/`: oxred classifies `testdata/` paths as test-side and never reverts them, which would leave nothing to revert and the `RED` case unreachable.
