# Verdicts, exit codes and JSON

## Verdicts and exit codes

| Exit | Verdict | Meaning |
|---|---|---|
| 0 | `RED` | every non-exempt diff-derived test fails twice on a production revert or a [confirmed line mutant](#line-mutant-evidence) |
| 10 | `NOT_RED` | no diff-derived test fails on a revert that builds |
| 11 | `PARTIAL` | some tests guard the change, some do not; the reason and `not_guarding` name the others |
| 12 | `BUILD_ONLY` | the tests "fail" on the old code only because it does not build or import: they prove that new code exists, not that it behaves |
| 13 | `HEAD_FAILS` | a diff-derived test (exempt ones included) fails, errors or flakes on head (a pytest run that dies on a missing import before any test runs is `INCONCLUSIVE`, not this — unless the missing module is a project module in the head tree, which stays this; likewise a vitest collection error on a package, or a package-provided tsconfig, that the caller's checkout resolves but the clone lacks) |
| 14 | `NO_TESTS` | the diff changes no test file of a supported runner, the changed test files add or change no test function, or every such test is skipped or never runs |
| 15 | `UNSUPPORTED` | the change adds tests oxred cannot address: in a language without an adapter (Swift, Kotlin, ...), or ones the runner reports but the diff parse cannot identify (`unidentified_test`); for the first case, when no adapter is selected but a changed test path is unsupported-language (`testAdapterFor(path) == "unsupported"`), the verdict is `NO_PROD_CHANGE` when no production path remains after `--prod` filtering and `UNSUPPORTED` when one does — a deleted test file does not select an adapter, so deleting `foo_test.go` and adding `tests/check.swift` is `NO_PROD_CHANGE` with no production change and `UNSUPPORTED` with one, although a changed Go test path is in the diff |
| 16 | `HOLDOUT_FAILS` | held-out tests fail on head |
| 17 | `REGRESSION` | a pre-existing test passed at the merge-base and fails at head, twice |
| 18 | `FLAGGED` | every test is `RED`, but a `--fail-on` finding fired (by default: runner config changed on a line that can steer tests) |
| 19 | `INCONCLUSIVE` | neither the file nor the fine revert builds, and the single-unit reverts that do build leave the test passing: they may not be on its path. No confirmed line mutant resolves the gap. Also: pytest fails at head on a missing import (`ModuleNotFoundError`/`ImportError` in collection or a conftest) and the module is not in the head tree — an environment failure, the reason names the interpreter and the module. Same for vitest, when both head runs hit a collection error (`Cannot find package`/`Failed to resolve import` on an npm package, or `Tsconfig not found` on a package's tsconfig) and the caller's checkout resolves the package (for a tsconfig, the full target as a regular file) that the clone lacks because its `node_modules` was not linked, or lacks the right source: the reason names it and the `--link` to pass (or the link source to replace). An alias-style tsconfig target (`$app/tsconfig`) names no package the caller can be shown to resolve, so it stays `HEAD_FAILS`; when the clone has no `node_modules` where the caller's checkout does, the reason adds a hint that a missing `--link` may be the cause. The same when `typescript` (the spec parser needs it) does not resolve in the clone and oxred's pinned TypeScript 6 cannot be installed either: the sandboxed parse reports it by exit status, the run ends `INCONCLUSIVE` before any test runs, and the reason says to pass `--link node_modules[=SRC]` naming an install that has it (the workspace root when it is hoisted). With a usable fallback the parse proceeds, so a missing-TypeScript verdict applies only when the fallback is also unavailable. Nothing in the caller's tree is read or run for this; a typescript that resolves but fails to load is an `ERROR`. A typescript with no stable JS compiler API (TypeScript 7) is parsed with that same pinned install, made once on first need; if it cannot be made, the parse stays an `ERROR`. A clone whose `node_modules` has no vitest (the parse worked, the runner is missing) is the same `INCONCLUSIVE`, with the same `--link` hint. Everything else stays `HEAD_FAILS`: a package or tsconfig file the caller's checkout does not resolve either (mistyped, undeclared), a relative or alias import, a relative or alias-style `extends`, and a pair of head runs that includes a collection error and differs (an environment error beside any other outcome is `HEAD_FAILS`, not `FLAKY`) |
| 20 | `NO_PROD_CHANGE` | no production path remains after `--prod` filtering, so nothing is guarded: the verdict comes either from the no-adapter early return when an unsupported-language test path is changed or from `overall()` rule 7 when every non-skipped, non-absent diff-derived test is `NO_PROD_CHANGE` |
| 21 | `GH_UNAVAILABLE` | `oxred recheck` only: `gh` is missing or not authenticated. A tool outcome, never a finding; no run has it as its verdict |
| 22 | `POLICY_FAIL` | a rule in the base commit's `.oxred/policy.toml` failed on the change. It replaces the verdicts that flag no problem — `RED`, `NO_PROD_CHANGE`, `UNSUPPORTED`, `INCONCLUSIVE` — and nothing else: every other verdict is already nonzero and flagging, so it is kept, and the policy failure is recorded as `policy_ok: false` plus the `policy` section |
| 2 | `USAGE` | bad arguments |
| 3 | `ERROR` | git/tool failure, or a test wrote into the tree (the JSON carries `error`) |

FAIL_TO_PASS checks the change's own tests against the [RED criteria](verdicts.md#verdicts-and-exit-codes). PASS_TO_PASS is the regression gate on pre-existing tests: pass at the merge-base and still pass at head.

`overall()` applies this precedence exactly:

1. `HEAD_FAILS` when any diff-derived test, exempt ones included, fails or flakes at head.
2. `NO_TESTS` when there is no non-exempt diff-derived test to consider (the all-exempted case included).
3. `HOLDOUT_FAILS` when the holdout report is failing.
4. `UNSUPPORTED` when there are unidentified tests or tests in unsupported languages. An unidentified assertion the diff itself shows (an assertion line changed inside a suite method, a Fuzz or Example function, a `TestCase` method, an `it.each` body: code no named test owns) is known before any test runs, so the run stops there: the verdict is `UNSUPPORTED` with the shape in the reason and `no test was run`, even when a test would have failed at head (`HEAD_FAILS`, rule 1) or the change has a held-out failure (rule 3). A run where every diff-derived test is exempted stays `NO_TESTS` (rule 2), whatever `--no-p2p` says (the early exit needs no merge-base run). Unidentified tests only the runner reveals are still decided here, after the runs.
5. `REGRESSION` when any `regression` finding fired.
6. `NO_TESTS` when every non-exempt diff-derived test is `SKIPPED` or `ABSENT`.
7. `NO_PROD_CHANGE` when every non-skipped, non-absent one is `NO_PROD_CHANGE`.
8. When every non-exempt diff-derived test is `RED`: `FLAGGED` if any `--fail-on` finding fired, otherwise `RED`.
9. `PARTIAL` when at least one is `RED`.
10. `BUILD_ONLY` when every non-skipped, non-absent one is `BUILD_ONLY`.
11. `INCONCLUSIVE` when at least one is `INCONCLUSIVE` and none is `NOT_RED`.
12. Otherwise `NOT_RED`.

Findings other than `regression` and `unidentified_test` never change the verdict except through `--fail-on` in step 8.

The policy stage is not part of `overall()`: it reads `.oxred/policy.toml` from the base commit (never the head, so a PR cannot relax its own rules) and checks the change against its rules (see the [CLI reference](cli.md#policy-rules-oxredpolicytoml)). No file at base: the stage is skipped and nothing in the output changes. Its verdict is folded in after `overall()`: a failed rule turns a `RED`, `NO_PROD_CHANGE`, `UNSUPPORTED` or `INCONCLUSIVE` into `POLICY_FAIL` (exit 22) — the verdicts that flag no problem — while every other verdict is already nonzero and flagging and `POLICY_FAIL` would hide it; those runs keep their verdict and exit code and carry `policy_ok: false` and the `policy` section. A config that does not parse fails the run as `ERROR` (exit 3) before any test runs.

Per-test verdicts (`tests[].verdict`): `RED`, `NOT_RED`, `BUILD_ONLY`,
`HEAD_FAILS`, `FLAKY` (the two head runs disagree), `SKIPPED`, `ABSENT` (the
runner never ran it: a build tag, a runner config that excludes it),
`UNSTABLE_ON_BASE` (failed once on the reverted code, then passed: not RED),
`INCONCLUSIVE`, `NO_PROD_CHANGE`.

## Go dependency revert

The file revert keeps Go dependencies at head so new imports resolve. When
an existing module's `require` version changes in `go.mod`, oxred retries
`changed` and `helper-changed` Go tests that received `NOT_RED` on
`file_revert`. It keeps the production files reverted and restores
`go.mod`, `go.sum` and `go.work.sum` to the merge base. Tests and
`go.work` stay at head.

A test that fails on both `dependency_revert` and `dependency_revert#confirm`
becomes `RED`. Its `decided_by` lists the modules reverted together, for
example `dependency_revert example.invalid/ui`. A build error, a pass or an
unconfirmed failure leaves the original `file_revert` decision intact.
Adding a requirement alone does not trigger this run. A diff with no
production files still follows the `NO_PROD_CHANGE` rule.

## Line mutant evidence

When a Go test would be `INCONCLUSIVE` with `reason_class: revert_build`,
oxred can decide it `RED` using a mutation on a changed production line.
The same diff-derived test must fail on that mutant twice, in the initial
run and its confirmation. The first such kill supplies `decided_by`, for
example `line_mutant m.go:5:5 condition-negation/negate-condition: c.Enabled to !(c.Enabled)`.

A kill by another test, including a pre-existing test in the `#full`
recheck, gives this test no credit. Neither does a package timeout without
an individual failure. If every mutant survives or the pass is disabled
with `--no-line-mutants`, the original verdict stands. Environment gaps,
`NOT_RED`, `BUILD_ONLY` and all other verdicts are unchanged. Survivor
findings still gate only through `--fail-on surviving_mutant`. The optional
`findings[].equivalence` field distinguishes a statically established
`equivalent` mutation from a `candidate` for review. The adjacent
`equivalence_reason` gives a short identifier for the rule. Omitted fields
mean no conclusion. `line_mutants.survived` includes both categories.

With `OXRED_TEST_COVERAGE=1`, `coverage.per_test.eligible` counts the passing
Go tests in scope and `measured` counts valid isolated profiles. When the
pass runs, a measured test has an `executed` array of records such as
`{"file":"calc.go","lines":[7,9]}`. An empty array means no attributable
changed lines. An absent field means the test was not measured. Identify
a test by its adapter, unit and name. The [coverage procedure](how-it-decides.md#individual-go-test-executions)
describes the bounds and exclusions.

## JSON shape

```
{
  "tool": "oxred",
  "repo": "...",
  "base_ref": "...",
  "head": "...",
  "merge_base": "...",
  "verdict": "PARTIAL",
  "exit_code": 11,
  "reason": "...",
  "reason_class": "env_setup",
  "adapters": ["go", "vitest", "pytest"],
  "prod_files": ["..."],
  "test_files": ["..."],
  "kept_files_not_reverted": ["..."],
  "prod_narrowed_by": ["..."],
  "tests": [{
    "id": "pkg::TestX",
    "adapter": "go",
    "unit": "pkg",
    "name": "TestX",
    "kind": "new|changed|helper-changed",
    "renamed_from": "TestOld",
    "verdict": "RED",
    "reason": "...",
    "decided_by": "file_revert|dependency_revert module[, module...]|fine_revert|mutants|line_mutant file:line:column operator: from to replacement",
    "head": [{"outcome": "pass", "msg": "..."}],
    "base": [{"variant": "file_revert", "outcome": "fail", "msg": "..."}],
    "reads_prod_source": true,
    "exempt": true
  }],
  "not_guarding": ["pkg::TestY (NOT_RED)"],
  "deleted_tests": ["..."],
  "moved_tests": ["..."],
  "tried": [{
    "variant": "file_revert",
    "files": ["..."],
    "applied": ["..."],
    "result": "..."
  }],
  "mutants": [{
    "id": "func Clamp",
    "file": "pkg/clamp.go",
    "tree": "fine_revert|head",
    "compiled": true,
    "killed_by": ["pkg::TestX"],
    "survived": ["pkg::TestY"]
  }],
  "line_mutants": {
    "generated": 3,
    "tried": 3,
    "killed": 1,
    "killed_by_existing": 1,
    "survived": 1,
    "not_built": 0,
    "inconclusive": 0
  },
  "coverage": {
    "supported": true,
    "covered": 2,
    "total": 5,
    "reason": "pytest: pytest-cov is not installed"
  },
  "uncovered": [{
    "file": "pkg/m.go",
    "lines": [7, 8, 10]
  }],
  "policy": [{
    "id": "sw-bump",
    "kind": "paired",
    "ok": false,
    "files": ["web/app.js"],
    "message": "1 changed file(s) match \"web/**\", but no changed file matches \"sw.js\"",
    "exempt_hint": "[no-sw-bump]"
  }],
  "policy_ok": false,
  "findings": [{
    "detector": "weakened_assert",
    "file": "...",
    "line": 12,
    "test": "TestX",
    "text": "...",
    "note": "...",
    "review_only": true,
    "gates": true
  }],
  "holdout": {
    "dir": "holdout",
    "status": "pass|fail",
    "tests": {"pkg::TestX": [{"outcome": "pass", "msg": "..."}]}
  },
  "exempt": ["pkg::TestZ"],
  "commands": ["..."],
  "runs": [{
    "variant": "base",
    "counts": {"pass": 228, "fail": 0, "error": 0, "skip": 0, "absent": 0},
    "unit_errors": {"pkg": "..."}
  }],
  "duration_s": 12.3,
  "error": "...",
  "sandbox": "on",
  "gates": "on",
  "setup": ["..."],
  "run_dir": "..."
}
```

Optional fields are omitted when empty. `reason_class` says what the verdict rests on: `env_setup` (the environment lacks what the run needs, such as a `--link`; the reason names the fix), `tool_unsupported_tests` (`UNSUPPORTED`), `revert_build` (`INCONCLUSIVE` because reverts cannot establish a verdict), `head_tests_fail` (a test ran and failed or flaked at head), `head_build_error` (head does not build, collect or set up, and no test ran), `canceled` (the run was cut short by a signal or deadline), `internal` (an oxred error), `judged` (the verdict is the finding: `NOT_RED`, `PARTIAL`, `BUILD_ONLY`, `HOLDOUT_FAILS`, `REGRESSION`, `FLAGGED`, `POLICY_FAIL`) and `nothing_to_judge` (`NO_TESTS`, `NO_PROD_CHANGE`); it is absent on a `RED` run. The [history](history.md) records it. `policy` and `policy_ok` are omitted when the base commit carries no `.oxred/policy.toml`, or one that declares no rules: the policy stage is skipped. A `mutants[].tree` is set only on the stub runs of a new Go file that a mixed diff repeats on the fine-revert and the head tree (a test is `RED` there only when the same stub kills it on both). `coverage` and `uncovered` are omitted when no coverage step ran; `--no-coverage` runs nothing and reports `coverage.supported: false` with the reason instead.

`line_mutants` counts the [line mutation pass](#line-mutant-evidence) separately from the single-unit `mutants` array. It is omitted when the pass did not run (`--no-line-mutants`, no diff-derived go test passing at head, a `--timeout` too small for one mutant run, or no mutation site on the changed Go lines). `generated` is before the cap; `tried` is killed + killed_by_existing + survived + not_built + inconclusive; `killed_by_existing` counts the mutants the diff-derived tests missed and a pre-existing test of the package killed in the whole-package recheck; `inconclusive` counts mutant runs that hit oxred's termination deadline or whose targets could not run for a reason other than a compile error. When one mutant run cannot fit in `--timeout` the pass is skipped and `line_mutants` is omitted, with a tried note naming the `--timeout` it needs. `counts` keys are the outcome values `pass`, `fail`, `error`, `skip` and `absent`; a key with no occurrences may be absent.

For a Go build failure, `msg` starts with `build failed:` and carries the first 20 lines of compiler output, including failures in dependency packages. Paths inside the run directory are relative to it. The human report prints the same error detail under the affected test.
