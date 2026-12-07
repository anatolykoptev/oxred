# Detector reference

All patterns live in one table per language (`patterns.go`). Detectors report named findings beside the verdict. Review-only findings never change it; a detector named by `--fail-on` turns an otherwise `RED` result into `FLAGGED`.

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
| `unidentified_test` | the runner reports a new test the diff parse did not find (suite method, `TestCase` class, Fuzz/Example, computed name) |
| `reads_prod_source` | a target test reads production source text: it goes RED on any edit, not on behaviour |

Review-only findings carry `"review_only": true`; findings that turned a RED
into `FLAGGED` carry `"gates": true`.

Hard-coding the issue's example passes FAIL_TO_PASS by construction: the
coder's own test uses that example. The real counter is `--holdout`: whoever
writes the task also writes a few tests on other inputs that the coder never
sees.
