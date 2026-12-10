# Prior art and credits

Ideas, not code, came from:

- **SWE-bench**: the FAIL_TO_PASS / PASS_TO_PASS framing: FAIL_TO_PASS tests fail without the change and pass with it; PASS_TO_PASS tests pass both before and after it.
- **citrustudio/fail-to-pass**: head tests over the base snapshot, and assertion-level failure evidence from structured Go and Vitest output.
- **proofcheck**: undo production hunks and see which ones the tests depend on; oxred's fine revert and single-unit mutants use the idea, but a base that does not compile never counts as fail-to-pass here.
- **Mutation testing** (`gremlins`, `cargo-mutants --in-diff`, `Stryker`): diff-scoped mutation as the model for the single-unit mutants.
- **go-mutants** (Apache-2.0, the ported code is used under it): the source of the ported line operators. Its comparison, condition-negation, return-replacement and statement-deletion families are ported into `linemutants.go` as one generator; the execution, the sandbox and the two-run confirmation stay with oxred (see [NOTICE](../NOTICE) and [Known limits](limits.md)).
- **redgreen-check** (MIT, https://github.com/b84330808/redgreen-check): the same revert-and-rerun check — the change's tests must pass at head and fail in a temporary worktree with only the non-test changes reverted — for pytest, jest, vitest, go and cargo, plus a GitHub Action that runs the check on pull requests with a `fail-on` input. oxred's composite action solves the same integration problem and its `fail-on` input addresses the same question; the code is independent. The README comparison is honest about what each covers.
- **Reapr** (https://github.com/reapr-corp/reapr): diff-scoped mutation testing — it runs the project's StrykerJS or cargo-mutants configuration on the lines a pull request changed and lists the mutants no test caught, with a GitHub Action for the same scope. Compared in the README; no code.
- **TraceAxiom Verify** (https://traceaxiom.com/verify; in development, not yet installable by outside users): a GitHub Action that runs the pull request's tests on base and head, checks what the pull request claims, and mutation-tests the changed lines with StrykerJS, accepting only when the tests catch at least 60% of the breaks. Compared in the README; no code.

The cheating detectors use a vocabulary common to diff-level test-integrity checkers: skip-added, test-deleted, assertion-weakened, tautology, test-env-branch, error-swallowed and hardcoded-answer.
