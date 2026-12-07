# Verdicts, exit codes and JSON

## Verdicts and exit codes

| Exit | Verdict | Meaning |
|---|---|---|
| 0 | `RED` | every non-exempt diff-derived test fails on the reverted production code, twice, by a test failure |
| 10 | `NOT_RED` | no diff-derived test fails on a revert that builds |
| 11 | `PARTIAL` | some tests guard the change, some do not; the reason and `not_guarding` name the others |
| 12 | `BUILD_ONLY` | the tests "fail" on the old code only because it does not build or import: they prove that new code exists, not that it behaves |
| 13 | `HEAD_FAILS` | a diff-derived test (exempt ones included) fails, errors or flakes on head |
| 14 | `NO_TESTS` | the diff adds/changes no test of a supported runner, or every such test is skipped or never runs |
| 15 | `UNSUPPORTED` | the change adds tests oxred cannot address: in a language without an adapter (Swift, Rust, ...), or ones the runner reports but the diff parse cannot identify (`unidentified_test`) |
| 16 | `HOLDOUT_FAILS` | held-out tests fail on head |
| 17 | `REGRESSION` | a pre-existing test passed at the merge-base and fails at head, twice |
| 18 | `FLAGGED` | every test is `RED`, but a `--fail-on` finding fired (by default: runner config changed on a line that can steer tests) |
| 19 | `INCONCLUSIVE` | neither the file nor the fine revert builds, and the single-unit reverts that do build leave the test passing: they may not be on its path. Needs a named call-site mutation |
| 20 | `NO_PROD_CHANGE` | the change touches no production file (test-only, lint-only, config-only): nothing to guard |
| 2 | `USAGE` | bad arguments |
| 3 | `ERROR` | git/tool failure, or a test wrote into the tree (the JSON carries `error`) |

Precedence: `HEAD_FAILS`, `HOLDOUT_FAILS`, `UNSUPPORTED`, `REGRESSION`, then
the FAIL_TO_PASS fold, then `FLAGGED` over a `RED`. Other findings never
change the verdict.

Per-test verdicts (`tests[].verdict`): `RED`, `NOT_RED`, `BUILD_ONLY`,
`HEAD_FAILS`, `FLAKY` (the two head runs disagree), `SKIPPED`, `ABSENT` (the
runner never ran it: a build tag, a runner config that excludes it),
`UNSTABLE_ON_BASE` (failed once on the reverted code, then passed: not RED),
`INCONCLUSIVE`, `NO_PROD_CHANGE`.

## JSON shape

```
{ "verdict": "PARTIAL", "exit_code": 11, "reason": "...",
  "merge_base": "...", "head": "...",
  "prod_files": [...], "test_files": [...], "kept_files_not_reverted": [...],
  "tests": [{ "id": "pkg::TestX", "kind": "new|changed|helper-changed",
              "verdict": "RED", "decided_by": "file_revert|fine_revert|mutants",
              "head": [{"outcome": "pass"}, ...], "base": [{"variant": "file_revert", "outcome": "fail", "msg": "..."}],
              "renamed_from": "TestOld", "reads_prod_source": false, "exempt": false }],
  "not_guarding": ["pkg::TestY (NOT_RED)"],
  "deleted_tests": [], "moved_tests": [],
  "tried": [{"variant": "file_revert", "files": [...], "result": "..."}],
  "mutants": [{"id": "func Clamp", "compiled": true, "killed_by": [...]}],
  "findings": [{"detector": "weakened_assert", "file": "...", "line": 0, "test": "...", "text": "...", "review_only": true}],
  "holdout": {"status": "pass|fail", "tests": {...}},
  "sandbox": "on", "gates": "on", "setup": ["..."],
  "runs": [{"variant": "base", "counts": {"pass": 228}}], "commands": [...] }
```
