# Prior art and credits

Ideas, not code, came from:

- **SWE-bench**: the FAIL_TO_PASS / PASS_TO_PASS framing: FAIL_TO_PASS tests fail without the change and pass with it; PASS_TO_PASS tests pass both before and after it.
- **citrustudio/fail-to-pass**: head tests over the base snapshot, and assertion-level failure evidence from structured Go and Vitest output.
- **proofcheck**: undo production hunks and see which ones the tests depend on; oxred's fine revert and single-unit mutants use the idea, but a base that does not compile never counts as fail-to-pass here.
- **Mutation testing** (`gremlins`, `cargo-mutants --in-diff`, `Stryker`): diff-scoped mutation as the model for the single-unit mutants.
- **go-mutants** (Apache-2.0, the ported code is used under it): the source of the ported line operators. Its comparison, condition-negation, return-replacement and statement-deletion families are ported into `linemutants.go` as one generator; the execution, the sandbox and the two-run confirmation stay with oxred (see [NOTICE](../NOTICE) and [Known limits](limits.md)).

The cheating detectors use a vocabulary common to diff-level test-integrity checkers: skip-added, test-deleted, assertion-weakened, tautology, test-env-branch, error-swallowed and hardcoded-answer.
