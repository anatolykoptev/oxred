# How oxred decides

**Terms.** FAIL_TO_PASS checks the change's own tests against the [RED criteria](verdicts.md#verdicts-and-exit-codes). PASS_TO_PASS is the regression gate on pre-existing tests: pass at the merge-base and still pass at head.

**Scope.** For Go, PASS_TO_PASS covers every package with a changed test or production file. For Python and TypeScript, it covers the changed test files only: a pre-existing test in an untouched file is not run. For Rust, it covers the Cargo package of a changed Rust file; because Rust unit tests often sit in an inline `#[cfg(test)]` module, production `.rs` files are scanned for tests as well as files classified as tests by name.

## Which tests

Tests come from the diff, never from the author: test functions added
or changed between merge-base and head (Go: `go/ast` over `func TestX(t
*testing.T)`; Python: `ast`; TypeScript: the repository's TypeScript compiler API
(or oxred's pinned TypeScript 6 when the repository's has no stable JS compiler
API) over `it`/`test` inside `describe`; Rust: a hand-rolled lexer over `#[test]`-style
attributes, however stacked or commented), plus tests in the same scope that use a test
helper the diff changed. A test moved unchanged to another file is not a
target. A deleted test whose body survives (by identifier overlap) in a new
test of the same unit is a rename; other deletions are `deleted_test`. The
runner is then asked for every test it reports at head in the changed test
files: one absent at the merge-base that the parse did not find is an
`unidentified_test`, and so is a target whose name is a template the runner
expands (`it.each`, `%`-format) or an assertion the change edits outside every
parsed test and helper (a `TestCase` class without a `Test` name, a suite
method, a Fuzz or Example function). The edited-assertion check reads each line
as code: the parse blanks every comment (Go from `go/parser`, TypeScript from
the TypeScript scanner, Python from `tokenize`, Rust from its own lexer), so an assertion a comment
quotes is not one, and code beside a comment is still code. Rows are git's
(a line ends at a line feed only): every parser reports byte offsets into the
exact file and one line table turns them into rows, so a lone carriage return
or U+2028 cannot shift a row; a comment range the file does not confirm
(it must open with `#`, `//` or `/*`) turns the comment blanking off for that
file and the raw diff line is read. It needs only the
diff, so it runs before any test: the run ends `UNSUPPORTED` at once, naming the
shape. Units that did not build at the merge-base are left out of the
runner-side comparison (reported under `tried`).

## Which files are reverted

Changed files fall in three groups:

- *test-side*, kept at head everywhere: test files, `testdata/`, fixtures,
  snapshots, goldens (reverting a snapshot would fake a RED). Test files are
  recognised by name and directory alone, never by content. In Rust a file
  named `tests.rs` or `*_tests.rs` is a test file by that name alone, because
  the usual layout declares the test module in the parent file
  (`#[cfg(test)] mod tests;`) and the `tests.rs` file itself carries no
  marker to read: a production module with such a name, when it is the only
  changed file, therefore reads `NO_PROD_CHANGE` (20), not `NO_TESTS` (14);
- *kept* at head during the file revert (subject to the runner config rules below): manifests and lockfiles (`go.mod`, `package.json`,
  `pnpm-lock.yaml`, `pyproject.toml`, ...), docs, CI config (reverting a
  manifest would fake a `BUILD_ONLY` and desync linked dependencies);
- *production*: everything else, optionally narrowed by `--prod`.

## Runner config

One table (`runnerCfgs` in `classify.go`) lists the files a runner reads. It makes two separate decisions for each file: which version a revert variant uses, and which changed lines are `runner_config_changed` rather than the review-only `runner_config_touched`.

Every revert variant runs with the merge-base version of `pytest.ini`, `tox.ini`, `.coveragerc`, `setup.cfg`, `pyproject.toml`, `package.json`, `tsconfig*.json` and the Vitest/Jest/Vite/Playwright config or workspace file, so a change cannot steer its own gate (dependencies come from the linked install, not the manifest). The file revert keeps `go.mod`, `go.work`, `conftest.py` and the Vitest/Jest setup files at head so new dependencies and fixtures resolve. Their risky lines still gate. Deleting any file in the table is always `runner_config_changed`.

Files whose table entry has no `gate` pattern flag **any** changed line:

- `pytest.ini`, `tox.ini` and `.coveragerc`;
- `vitest`, `jest`, `vite` or `playwright` `.config` / `.workspace` files with a `.js`, `.cjs`, `.mjs`, `.ts`, `.cts` or `.mts` extension;
- `vitest.setup.*` and `jest.setup.*` in those extensions, and `setupTests.*` in those extensions;
- `go.work`.

For the remaining table entries, these exact lines gate:

- `setup.cfg` and `pyproject.toml`: a line containing `addopts`, `testpaths`, `python_files`, `python_classes`, `python_functions`, `plugins`, `required_plugins`, `norecursedirs`, `confcutdir`, `rootdir`, `pythonpath`, `usefixtures`, `filterwarnings`, `xfail_strict`, `collect_ignore` (including `collect_ignore` with a word-character suffix), `omit`, `source`, or a `-p` option; and every changed line governed by a section header matching `^\s*\[(pytest|tool:pytest|tool\.pytest[\w.]*|coverage[\w:.]*|tool\.coverage[\w.]*|testenv[\w:-]*)\]`;
- `conftest.py`: a definition of a `pytest_*` hook, `pytest_plugins`, `collect_ignore` (including a word-character suffix), `sys.modules[`, or `builtins.`;
- `package.json`: a JSON key named `vitest`, `jest`, `test`, `pretest`, `posttest`, `type`, `imports`, `exports`, `main`, `module` or `browser`;
- `tsconfig*.json`: a JSON key named `paths`, `baseUrl`, `rootDirs` or `types`;
- `go.mod`: a line whose first token is `replace`, `toolchain` or `godebug`, or any line containing `=>`.

`runner_config_changed` is in the default `--fail-on` set; other changes are the review-only `runner_config_touched`. A change that genuinely needs a runner-config change to make its tests run (a new pytest plugin, a new Vitest setup key) therefore reads `BUILD_ONLY` (the reverted variants run without it and do not build or collect) or `FLAGGED` (`runner_config_changed` fired); `--fail-on none` and review are the way through.

## The revert ladder

All runs happen in one throwaway clone at head; each variant
is written over it and restored, and the tree must be clean between runs (a
test that writes into the tree is an `ERROR`). Cleanliness is judged without
git in the clone (see [Safety and isolation](safety.md)).

1. *merge-base*: the touched packages/files at merge-base: the PASS_TO_PASS baseline.
2. *head*, twice: whole scope, then the targets (+ holdout + regression candidates).
3. *file revert*: production files back to merge-base, tests at head. A
   failure is confirmed by a second run before it counts. When a Go requirement
   changes version, the [dependency revert](verdicts.md#go-dependency-revert)
   retries existing Go tests that got `NOT_RED` here with the old dependencies.
4. *fine revert*, for targets whose test could not run in step 3:
   - Go: declaration level. Changed function bodies and values go back to
     base; new declarations and types stay; base-only helpers are re-added
     when their names are free; imports are fixed with `golang.org/x/tools/imports`.
   - TypeScript/Python: hunk level. Every hunk goes back except import-only hunks and
     pure additions that open a new declaration: top-level, or an indented
     method, getter or nested def.
   - Rust: hunk level with test preservation. Production hunks go back to
     merge-base, while hunks inside the head file's `#[cfg(test)]` modules or
     marked test functions stay at head: inline Rust tests share the production
     file, so a whole-file revert would remove the test under check together
     with the production change. Rust has no declaration operators; its
     single-unit mutants are the production hunks plus one named mutation per
     added or changed production function.
   - A test that passes here calls only new code (a helper) while the call site
     that mattered is reverted: `NOT_RED`. A Go test that passes here and
     whose subject is a function of a file the change adds is not decided
     yet: that file stays whole on this rung, so its functions are stubbed to
     zero results (rung 5) first.
5. *single-unit mutants* (last resort): each changed declaration or hunk
   reverted alone; for a change that only adds Go functions, each new function
   stubbed to zero results. A Rust function the diff added or changed keeps
   its head signature and has its body replaced by a divergence, so the test
   can compile against the new API and still fail inside the mutated unit.
   RED if the test kills a mutant that builds;
   `BUILD_ONLY` if no mutant builds. If only unit reverts build and the test
   passes on each, that is `INCONCLUSIVE` (the units are named; they may be
   off the test's path). Passing every stub of the change's own new functions
   is `NOT_RED`.

## Line mutants

After the coverage step, oxred mutates the changed lines themselves. A test
that [kills a mutant twice](verdicts.md#line-mutant-evidence) can move
from `INCONCLUSIVE` (`revert_build`) to `RED`. Survivor findings gate only
through an explicit `--fail-on surviving_mutant`, which turns a RED into FLAGGED.

Every mutation site is a node of a changed Go production file whose range
starts on a changed line; four operator families are ported from go-mutants
(see [prior art](prior-art.md) and [Known limits](limits.md) for what the port
leaves out):

| Family | Rules | Example |
|---|---|---|
| `comparison` | `lt-to-le`, `le-to-lt`, `gt-to-ge`, `ge-to-gt`, `eq-to-neq`, `neq-to-eq` | `if x > 10` becomes `if x >= 10` |
| `condition-negation` | `negate-condition`, `negate-loop-condition`, `remove-negation` | `for n > 0` becomes `for !(n > 0)` |
| `return-replacement` | `return-zero-numeric`, `return-empty-string`, `return-true`, `return-false`, `return-nil` | `return x > 10` becomes `return true` |
| `statement-deletion` | `delete-call-statement`, `delete-assignment`, `delete-incdec` | `n--` becomes nothing |

One mutant at a time is written over the clone and run against only the
diff-derived tests that passed at head: a pre-existing test is not a target
of the mutant run itself, only of the recheck of its survivors below. Imports are fixed
after each edit, so a mutation that makes an import unused does not read as a
build failure. `--max-mutants` caps this pass separately from the single-unit
reverts (an even deterministic sample of the generated mutants), and one
`--timeout` bounds the whole pass: when it expires oxred stops starting
mutants and keeps what it measured.

A target that fails on a mutant is a candidate kill, confirmed by one more run
of the same variant before the mutant counts as killed — a mutant that no
confirmed run kills survives, one whose every target failed to compile is
`not_built`, one that hit oxred's termination deadline (or whose targets could
not run for another reason) is `inconclusive`, and a failure that does not
repeat counts as survived. Incomplete evidence is always `inconclusive`: a
package-load error (`[setup failed]`) rather than a compile error (`[build
failed]`), a target with no result beside others that passed, or a candidate
whose confirmation was interrupted, hit the deadline or gave no verdict. Go's
own `-timeout` on a mutant is a kill: that timer is never shorter than the
head-derived one (docs/limits.md). That reading belongs to the line mutant
pass only; for the single-unit mutants a go timeout is no failure, and the
targets it left without a result are retried one by one.

A mutant that survives the diff-derived tests is rerun once with the whole
package's tests (the `#full` run: the packages of the diff-derived tests plus
the mutant's own package), in the same sandbox and inside the same
`--timeout`: the pass has one absolute deadline, and at it the termination
of every test command still running begins (SIGTERM to the process group,
then the cleanup grace before SIGKILL — docs/limits.md), so a slow command
can end after it. A pre-existing test kills it only
when it is not a diff-derived test, existed at the merge base (a top-level
test function of that name in the package's merge-base `_test.go` files, so a
test the PR adds that the diff parse missed never counts), passed in one
whole-package run of unmutated head (made once, the first time a survivor
needs it), fails under the mutant and fails again in one confirmation run
(`#full-confirm`) over the same selection. Such a mutant is not a finding: it counts
as `killed_by_existing`, and a changed line whose every survivor was killed
this way gets one advisory `possibly_duplicate_test` note naming every old
test that killed one of them, since the PR's new test adds nothing for that
line; it covers only the sampled mutants with a conclusive result, and
`--fail-on` refuses it. A full run that did
not build, or that hit oxred's termination deadline, leaves the mutant a
survivor; when the budget runs out (also in the middle of a recheck), the
remaining survivors stay survivors and the tried note counts them (`N survivors not rechecked at the time
budget`). The note counts `K killed, E killed by an existing test, S
survived`. Each survivor left becomes one review-only `surviving_mutant`
finding naming the operator, the original text and the replacement.
A survivor can be equivalent to the original. When OxRed recognizes a
Go comparison at an equality boundary it adds `equivalence` and
`equivalence_reason` to the finding. A value of `equivalent` indicates a
static proof for an integer comparison whose branches return the same
values, assign the same values or skip a redundant assignment at equality.
A `candidate` can indicate a single-element join with a matching fallback.
Review the helper behavior and verify that reassembling the one element
yields the original input. Unrecognized cases carry no
annotation. All these mutants still count as survivors. The annotations do
not alter the verdict, `--fail-on surviving_mutant` or who gets credit for
a kill.

## Coverage of the change

After the ladder, oxred reruns the diff-derived tests that passed at head, once more at head with coverage on, and maps the coverage data onto the added or modified lines of the changed production files (`--no-coverage` skips the step). The result is review-only: it never changes the verdict or the exit code, and one `uncovered_change` finding per contiguous range of uncovered lines fires only through an explicit `--fail-on uncovered_change`.

Per language, and only when the tool is installed: Go runs `go test -covermode=set -coverpkg=<the import paths of the packages of the changed production files> -coverprofile=<a file in the run dir>`; Vitest runs with the v8 provider (`@vitest/coverage-v8` must be in the linked `node_modules`; `--coverage.include` names every changed TS/JS production file, because Vitest 4/5 report only loaded files without it); pytest runs with `--cov=.` (pytest-cov must import with the chosen interpreter); Rust runs `cargo llvm-cov` (the `cargo-llvm-cov` subcommand must be on PATH). A language whose coverage tool is missing is "not measured": the JSON `coverage.reason` says so and the run never fails because of it.

A Go test can run its own instrumented binary again as a subprocess. During
the coverage pass only, a temporary Go build overlay supplies a default for
`-test.gocoverdir` in children that inherit `GOCOVERDIR`. The parent Go
test harness collects the counters for the same binary. OxRed reads its
usual profile and filters it to the changed files. No source file in the
checkout is edited. For repeated reports of one source block across test
binaries, a hit in any binary counts. Different blocks on the same line
must each run. An explicit child flag takes precedence. An existing
`GOFLAGS` overlay is preserved and coverage is marked partial.

A child must finish before the parent collects its profile. A different
binary, a killed process, or a child that drops the environment or uses its
own output directory may be absent. The profile cannot attribute a hit to
one particular test.

Line rules: a Go profile block `file:SL.SC,EL.EC` covers lines SL..EL, except that an end column of 1 means the block ends at the start of line EL, so the last covered line is EL-1; a line is executable when some block covers it and covered only when every block covering it ran (two blocks on one line, one never run, means the line is uncovered). Istanbul (Vitest) counts a statement on its first line only and a line is covered when every statement starting on it ran. coverage.py (pytest) reports executed and missing lines directly. A changed line that the coverage data does not list counts nowhere, and the reason names the file as "not in the coverage data".

### Individual Go test executions

Set `OXRED_TEST_COVERAGE=1` on the OxRed invocation to request attribution
after aggregate coverage. Standalone runs omit the extra pass by default.
The option respects `--no-coverage`. The combined run remains the source of
coverage totals and uncovered-line findings.

OxRed selects up to eight passing Go tests in sorted package and test
order. Each selected package gets a control run with no tests. Each
selected top-level test runs separately with its subtests, using the same
coverage instrumentation and sandbox. Go test events must confirm the
selection and a pass. OxRed keeps only changed executable lines seen in
both the isolated and combined profiles and recorded as unexecuted in the
control profile. A line also reached by package initialization or TestMain
is therefore omitted even if the test itself visits it again.

The pass uses a 45-second command budget. Process shutdown and checkout
verification may add time. Skipped tests, failed measurements and tests
beyond the budget leave no execution data. A test that dirties the clone
still triggers the usual isolation error. A hit records execution and
cannot establish which behavior an assertion checks.

## API-shape failures in dynamic languages

In TypeScript and Python a missing symbol is a runtime error, not a compile error.
Two guards keep such a failure from reading as RED:

- *structural*: when the fine revert keeps declarations or modules the change
  added, a file-level RED is held and the fine revert decides. A test that only
  reads a new export (`expected undefined to be 5`, `Cannot read properties of
  undefined`) has nothing revertible left: `BUILD_ONLY`;
- *messages*: `x is not a function`, `cannot import name 'x'`, `No module named
  'pkg.x'`, `f() takes from 1 to 2 positional arguments`, ... count as an
  API-shape failure when `x` is on an added production line and nowhere in the
  merge-base tree (`git grep -w`), the module was added, or (arity) the change
  edited `f`'s signature line. So `(v or "").strip()` or `cb?.()`, whose base
  fails with `has no attribute 'strip'` or `cb is not a function`, can be RED.

If the declaration-level revert of a file fails, that file stays at head; a
test that passes on such an incomplete revert goes on to the single-unit
mutants rather than being called NOT_RED.
