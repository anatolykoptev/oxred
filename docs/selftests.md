# Self-test coverage

[CONTRIBUTING.md](../CONTRIBUTING.md) describes how to run `./selftest.sh` and which runner environment variables it reads. A missing pytest or Vitest runner fails the suite. Platform-specific guard coverage requires the platform feature it exercises; in particular, the full sandbox coverage requires macOS.

Throwaway fixture repositories cover every verdict and every guard: each RED rung
(file, fine, mutant, stub); helper-only `NOT_RED` (Go and TypeScript); `BUILD_ONLY` for
a new export, a new module and an arity change; `INCONCLUSIVE`; `PARTIAL` and
`--exempt`; `FLAKY`, `UNSTABLE_ON_BASE`, `REGRESSION`, `FLAGGED`,
`NO_PROD_CHANGE`, `UNSUPPORTED` (Swift; Fuzz/Example; `TestCase`; `it.each`),
`USAGE`, `ERROR` on a dirty tree; a rename; runner config from base; a Python
bank of small attempts, one per cheat pattern; and the safety guards: environment
scrubbing, private HOME, timeout and process-group kill, `--link` copies, symlink
paths, planted git config in the clone, a forged runner report, the read-only
Go build cache, sandbox denial of writes, reads under the caller's home, the network,
host loopback listeners and the Keychain, and a linked worktree as `--repo`.

The diff-coverage step has Go fixtures: a partly covered change (review-only `uncovered_change` findings, the verdict unchanged), an all-covered change, `--fail-on uncovered_change` gating the same fixture (RED becomes FLAGGED, exit 18), `--no-coverage`, and a coverage tool failure — a head test that refuses to run under the coverage flags, because no fixture fails honestly under `-coverpkg` alone (instrumentation is semantics-preserving): the failure stays a coverage Reason and the verdict is still printed. The pytest-cov and `@vitest/coverage-v8` run paths have real end-to-end fixtures because `./selftest.sh` pins those coverage tools. Pure parser tests cover the block/statement semantics and JSON key order. Hostile-input tests use parent escapes, absolute outside paths, symlinked directories, huge ranges and arrays, a shrunken parse deadline and planted marker strings; the bounded-reader tests still drive the adapters with stubbed toolchains so planted symlink/FIFO reports are refused without a real toolchain.

The line mutant pass has fixtures of its own: a generated-mutant list compared against the reference tool's operators on one source, a change some of whose mutants survive (`surviving_mutant` findings, review-only, the verdict unchanged), one every mutant is killed by, pre-existing tests in the whole-package recheck of the survivors (one that kills every survivor of a line and yields a `possibly_duplicate_test` note, one that kills some, one that kills none, one that already fails at head and never kills, a seeded fuzz target the PR adds that never counts as pre-existing, an order-dependent test whose single failure does not repeat in the same selection, a mutant whose own package holds the killing test, a line with several killers), a `--max-mutants` cap and `--no-line-mutants`.

The policy stage ([cli.md#policy-rules](cli.md#policy-rules)) has fixtures of its own: each rule kind fails when its change is missing (a `paired` change without its partner, a `title` off-pattern, a `new_file` without the index entry or the front-matter keys, a `mode` that loses the executable bit) and passes when the paired change, title, front matter or exec bit is there; the exempt marker in the PR title skips a rule; the config is read from the base commit (a head-only config is ignored and a head rewrite of the base config cannot relax it); a failed rule on a clean test verdict is `POLICY_FAIL` (exit 22) with the history record counting it, while a verdict that already flags is kept and the failure is additive; and a config that does not parse is `ERROR`.
