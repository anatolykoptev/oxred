# Known limits

- A failure must repeat in a confirmation run before it counts as RED; a
  timing-dependent failure that does not repeat reads `UNSTABLE_ON_BASE`.
- A test that asserts on production source text goes RED on any edit; it is
  flagged (`reads_prod_source`), not demoted.
- Detectors are line patterns, not data flow: multi-line tautologies and
  helper-wrapped assertions can slip through, and a legitimate test update
  reads as `changed_test`.
- What the author did outside the diff (claimed tests passed without running
  them, ignored a failing run, edited tests then reverted them) leaves no
  trace here: that is a transcript check.
- Vitest targets are matched by full test name; tests named by a computed
  expression or `it.each` templates are matched only if the names line up.
- The line mutant pass is Go only and carries only four of the reference
  tool's operator families (comparison, condition-negation,
  return-replacement, statement-deletion; ported from go-mutants, see
  [prior art](prior-art.md) and [NOTICE](../NOTICE)). Left out on purpose: the
  reference's arithmetic, boolean-connective, boolean-literal, bitwise,
  branch-replacement, neutral-value, error-swallowing and labeled-branch
  families; everything that needs `go/types` (named and generic result types,
  error-typed results, type-based gates, panic introduction and termination
  proofs); and the reference's suppression comments. The fine revert and the
  single-unit mutants still stand in for the gate's narrower question.
- A surviving line mutant is not proof of a weak test: an equivalent mutant
  (a boundary the change never reaches, a rewrite the runner cannot observe)
  survives by construction, a mutant that does not compile is counted as
  `not_built`, and one whose run hit oxred's deadline, or whose tests could
  not run for another reason, as `inconclusive`; neither is a kill.
- Go is addressed per top-level test function (`-run ^(TestA|TestB)$`): a
  changed subtest makes its whole parent test the target. pytest parameters
  and Go subtests fold onto their declaration.
- TypeScript/Python have no stub rung: a pure-addition change whose tests only reach
  the new code reads `BUILD_ONLY`.
- A test can fingerprint the revert (hash the production file, `git status`,
  mtimes) and fail on purpose. The base runner config closes the config route,
  and the clone has no remote, but test code is code: a determined author of the change
  can still fake a RED. Holdout tests and review are the counter.
- A test process can leave the process group (`setsid`) and outlive the
  timeout; the same allow-by-default sandbox profile still applies to it, but that
  profile does not confine signals, bind/listen, or Mach services beyond its denials.
- Test code that runs inside the reporting process (pytest; Vitest's threads
  pool) can tamper with the report in memory; the pipe only stops a rewrite
  from outside it. Go's `test2json` framing can be imitated by a test that
  prints the framing byte itself.
- Within one run, test code can write the private Go cache overlay and the
  private caches, and so influence later variants of the same run (never the
  host).
- Loopback is open to ports nothing listened on when a command started: a host
  service that starts listening mid-command is reachable until the next
  command. An allow list of the ephemeral range would close that, but SBPL has
  no port ranges and the enumerated list costs 1-3 s of profile compile per
  command.
- Reads outside the user-data roots are open: `/usr`, `/Library`, `/opt` and
  the rest of the system. File metadata (not content) of the directories above the
  allowed paths is readable.
- The environment scrub is name-based: it drops names containing `TOKEN`, `SECRET`,
  `PASSWORD`, `PASSWD`, `CREDENTIAL`, `AUTH`, `API_KEY`, `PRIVATE_KEY` or
  `ACCESS_KEY`, names starting with `AWS_`, `GH_` or `GIT_CONFIG`, and exactly
  `SSH_AUTH_SOCK`. A credential inside `DATABASE_URL` or a `*_DSN` value does not
  match those names and passes through.
- A private Go module that needs the caller's git credentials (`~/.gitconfig`, an ssh
  agent) to download is not fetched: `go mod download` runs with the test
  environment. Have it in the module cache first.
- No real Python pull request has been run under the sandbox yet; the Python paths are
  covered by fixtures only.
- `--python` pointing at a virtualenv with an editable install of the repository
  imports the caller's checkout and bypasses every revert; only a `--link`ed
  virtualenv is repointed at the clone. Pass the virtualenv with `--link .venv`.
  The same holds for the repository's own `.venv` when oxred picks it
  automatically (uv/venv projects keep it in the main checkout): its editable
  installs still point at the caller's checkout. A pytest run that fails at
  head on a missing import is reported as `INCONCLUSIVE`, never `HEAD_FAILS` —
  unless the missing module is a project module in the head tree, which stays
  `HEAD_FAILS`.
- A repository pinning a newer Go toolchain gets it through the pre-sandbox `go mod
  download` (the caller's `GOTOOLCHAIN` is kept); that path is not covered by
  a fixture.
- The diff-side unaddressable-test check matches assertion lines; an edit to a
  non-assert line of such a test is not seen.
- An incomplete declaration-level revert (one file could not be reverted)
  sends passing tests on to the mutants instead of `NOT_RED`.
- The coverage step shows execution, not that anything is asserted: a test
  that calls a changed line without checking its result still counts as
  covered.
- The coverage reports are plain files in the run directory that test code
  can rewrite (safety.md, "The coverage run is a test run"). The parsers
  cannot be driven into report-controlled filesystem access or report-sized
  retained state, but a forged report can still mislead the review-only
  result and hide uncovered lines — `--fail-on uncovered_change` is not a
  trustworthy gate against a hostile author.
- A report larger than 64 MiB, a malformed report, an istanbul statement
  table over the changed-line bound, or a report that exceeds the read/parse
  time budget makes coverage unavailable rather than partial.
- TypeScript and Python count only the first line of a multi-line statement:
  a changed continuation line of one statement falls outside the measurement.
- A line mutant that makes a loop never end is killed by Go's own `-timeout`,
  not by an assertion: the run is a kill, but the evidence says only "this
  change made the test hang". Each mutant run (and its confirmation run)
  carries its own `go test -timeout` instead of the `--timeout`-derived one:
  `max(10 s, 4 x the head run's measured wall time)`, derived from the head
  run only, as Stryker (`timeoutFactor`) and PIT (`timeoutFactor`,
  `timeoutConstant`) derive theirs from the baseline run. `--timeout` never
  shortens it: a go timer below the head-derived one could read a slow but
  correct test as a kill. `--timeout` is only the outer budget. A mutant
  run's termination deadline (SIGTERM to the process group; SIGKILL follows
  up to 30 s later if it is still alive) is its go timeout plus the 20 s
  grace, and when that does not fit in `--timeout` the pass is skipped as
  inconclusive with a note naming the `--timeout` it needs. A run ended by
  that deadline rather than by go's timer (a build and startup slower than
  the grace, a test binary that cannot be timed out) is `inconclusive`:
  never a kill and never `not_built`. Filtered mutant runs and their
  confirmations use the second head run, which already includes every
  selected test. The pass budget check and all whole-package rechecks
  use the slower of the two head runs. This is also the fallback if the
  filtered timing is unavailable. The constants are `goTimeoutMin` and
  `runGrace` (core.go) and `lineMutTimeoutFactor` (linemutants.go).
- The edited-assertion check blanks comments but not string literals, so an
  assertion-shaped string (a code sample in a raw string, a Python docstring
  holding `assert x == y`) changed outside every test still reads as an
  assertion (tracked in #93).
- A Python or TypeScript test file that is not valid UTF-8 is a parse error
  (the run ends `ERROR`): the parse scripts report byte offsets into the file,
  which a lossy decoding would make untrue.
