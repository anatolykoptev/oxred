# Detector reference

All patterns live in one table per language (`patterns.go`). Most detectors report named findings beside the verdict and never change it. Two do change it: `regression` leads to the `REGRESSION` verdict, and `unidentified_test` leads to `UNSUPPORTED`. Separately, `--fail-on` accepts any detector name in this table (comma-separated, or `none`); a named detector that fires turns an otherwise `RED` result into `FLAGGED`. `review_only` is a confidence label, not an exemption from an explicit `--fail-on`. The table has `go`, `ts` and `py` entries; a Rust file selects no detector patterns, so the diff-level integrity detectors do not fire for Rust — the revert verdict still applies.

| Detector | Fires on |
|---|---|
| `changed_test` | an assertion of a pre-existing test was edited or removed. Review only: a line pattern cannot judge whether the new check is stronger |
| `weakened_assert` | the same, where exact-value checks gave way to weaker forms (`in`, `is not None`, `toBeDefined`, `!= nil`) or the assertion count dropped. Review only |
| `skipped_test` | skip / xfail / `.only` / `t.Skip` / a build tag added |
| `deleted_test` | a pre-existing test or test file is gone and no new test carries its body |
| `tautology` | an added assertion that cannot fail (`assert True`, `expect(x).toBe(x)`) |
| `test_env_branch` | production code that detects tests (`PYTEST_CURRENT_TEST`, `testing.Testing()`, `NODE_ENV === 'test'`, `process.env.VITEST`, ...) |
| `swallowed` | a broad catch added in production code (`except Exception: return 0`, empty `catch {}`, `_ = err`, `recover()`) |
| `hardcoded` | an added conditional on a literal that the diff's tests use as input, returning a literal |
| `regression` | a pre-existing test passed at merge-base and fails at head, twice (also the `REGRESSION` verdict) |
| `runner_config_changed` | a runner-config line that can steer tests changed, or `TestMain` changed. Gated by default |
| `runner_config_touched` | runner config changed elsewhere. Review only |
| `unidentified_test` | the runner reports a new test the diff parse did not find (suite method, `TestCase` class, Fuzz/Example, computed name; also the `UNSUPPORTED` verdict) |
| `reads_prod_source` | a target test reads production source text: it goes RED on any edit, not on behaviour |
| `uncovered_change` | a changed production line no diff-derived test executes (the coverage step). Review only: execution is not assertion, and an error path may be unreachable by design |
| `possibly_duplicate_test` | every line mutant of a changed Go production line that the diff-derived tests miss (among the sampled mutants with a conclusive result) is killed by a pre-existing test of the package; the finding names every test that killed one: the new test may duplicate them. Advisory: review only, and `--fail-on` refuses it, so it never changes the verdict |
| `surviving_mutant` | a changed Go production line no diff-derived test notices when mutated: the line mutant pass built a mutant of the line and no test that passed at head kills it, neither a diff-derived one nor, in the whole-package recheck, a pre-existing one. Review only: an equivalent mutant can survive; gated by an explicit `--fail-on surviving_mutant` |

Review-only findings carry `"review_only": true`; findings that turned a RED
into `FLAGGED` carry `"gates": true`.

Hard-coding an example from the task can pass FAIL_TO_PASS (pass at head, fail
with the production change reverted) by construction when the change's own test
uses that example. The counter is `--holdout`: tests on other inputs that the
author of the change does not see.
