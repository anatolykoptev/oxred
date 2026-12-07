# oxred

## What oxred does

oxred checks whether the tests added or changed by a pull request really guard that pull request's production change.
It runs those tests at the PR head, then reruns them against a throwaway copy in which the production change is reverted to the merge-base: a guarding test must pass at head and fail on the reverted code by a real test failure (an assertion, panic, or wrong value), not by a build, import, or collection error.
For Go (`go test -json`), TypeScript/JavaScript (Vitest JSON reporter), and Python (pytest JUnit XML), it also checks pre-existing tests for regressions, can run held-out tests, and reports diff-level test-cheating patterns beside a machine-readable verdict.

## Why it exists

A coding agent, or a hurried human, can ship a fix together with a test that passes whether or not the fix is there: the test calls a helper instead of the changed path, its assertion cannot fail, it is skipped, or it "fails" on the old code only because a new symbol does not compile.
A green CI run does not catch any of that.
Every test outcome in oxred comes from the runner's structured output, never from matching prose.

## Install

```
go install github.com/anatolykoptev/oxred@latest
```

Go 1.27+ is required to build oxred. At run time you need `git`; `go` for Go repos; `node` plus the checked repo's own `vitest` and `typescript` for TypeScript/JavaScript repos (TypeScript must be <= 6 because TypeScript 7 has no stable JavaScript compiler API yet); and `python3` with `pytest` for Python repos.

## Quick start

Check a pull request (this uses `gh` to resolve the PR's base and head commits):

```
oxred --repo PATH --pr N
```

Or check any two revisions directly:

```
oxred --repo PATH --base BASE --head HEAD
```

`--base` and `--head` may be any commits. oxred always runs the comparison from `merge-base(BASE, HEAD)` to `HEAD`, so passing the base branch tip is fine. To resolve a pull request by hand:

```
gh pr view N --json baseRefOid,headRefOid          # BASE = baseRefOid, HEAD = headRefOid
git fetch origin <baseRefOid> <headRefOid>         # oxred also fetches a missing commit itself
git merge-base <baseRefOid> <headRefOid>           # what oxred reverts to
```

The JSON summary goes to stdout (or to `--json`), and a short human report goes to stderr.

### Flags

| Flag | Meaning |
|---|---|
| `--repo DIR` | git checkout or linked worktree to check (default `.`); it is never modified because oxred uses a throwaway shared clone |
| `--pr N` | pull request number; needs `gh` |
| `--base REF` | base revision |
| `--head REF` | head revision |
| `--prod PATH` | narrow the production set to these files/dirs (repeatable). Default: every changed file that is not test-side or kept (below) |
| `--link NAME[=SRC]` | copy `SRC` (default `REPO/NAME`) into the throwaway clone: `node_modules`, `.venv`. An APFS clone or reflink where the filesystem has one, so it is cheap; test code can never write into the source. A copied virtualenv has its editable-install paths repointed at the clone |
| `--holdout DIR` | held-out test files laid out like the repo (`DIR/tests/test_x.py`); copied in at head only; all must pass twice |
| `--exempt ID` | exempt a diff-derived test from the RED requirement (repeatable; echoed in the JSON). An exempt test still must pass at head |
| `--python PATH` | interpreter for pytest (default `CLONE/.venv/bin/python`, else `python3`) |
| `--js-root DIR` | repo-relative dir where Vitest runs (default `.`) |
| `--vitest-arg ARG` | extra argument for `vitest run` (repeatable) |
| `--go-tags TAGS` | build tags for `go test` |
| `--timeout D` | per test command (default 10m): SIGTERM to the whole process group, SIGKILL 30 s later |
| `--max-mutants N` | cap on single-unit reverts in the last fallback (default 16) |
| `--json FILE` | write the JSON there instead of stdout |
| `--fail-on DET[,DET]` | findings that turn a `RED` into `FLAGGED` (exit 18). Default `runner_config_changed`; `none` disables; an unknown name is a usage error |
| `--no-p2p` | skip the merge-base run. This turns off two gates, REGRESSION and the unidentified-test check; the JSON says `"gates": "off: ..."` and the text report prints it |
| `--loopback-port N` | under the sandbox, let test code reach this loopback port even though something on the host listens there (repeatable, comma list) |
| `--no-sandbox` | run test code without `sandbox-exec` on macOS (the JSON records `sandbox: off`) |
| `--keep` | keep the run dir (clone, outputs, private HOME) and print it as `run_dir` (debugging) |

Environment: `OXRED_LOCK` (lock file path, default under the user cache
dir) and `OXRED_LOCK_WAIT` (how long to wait for another run, default 30m).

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

## How it decides

**Scope.** For Go, PASS_TO_PASS covers every package with a changed test or production file. For Python and TypeScript, it covers the changed test files only: a pre-existing test in an untouched file is not run.

**Which tests.** From the diff, never from the author: test functions added
or changed between merge-base and head (Go: `go/ast` over `func TestX(t
*testing.T)`; Python: `ast`; TS: the repo's TypeScript compiler API over
`it`/`test` inside `describe`), plus tests in the same scope that use a test
helper the diff changed. A test moved unchanged to another file is not a
target. A deleted test whose body survives (by identifier overlap) in a new
test of the same unit is a rename; other deletions are `deleted_test`. The
runner is then asked for every test it reports at head in the changed test
files: one absent at the merge-base that the parse did not find is an
`unidentified_test`, and so is a target whose name is a template the runner
expands (`it.each`, `%`-format) or an assertion the change edits outside every
parsed test and helper (a `TestCase` class without a `Test` name, a suite
method). Units that did not build at the merge-base are left out of the
runner-side comparison (reported under `tried`).

**Which files are reverted.** Changed files fall in three groups:

- *test-side*, kept at head everywhere: test files, `testdata/`, fixtures,
  snapshots, goldens (reverting a snapshot would fake a RED);
- *kept*, never reverted: manifests and lockfiles (`go.mod`, `package.json`,
  `pnpm-lock.yaml`, `pyproject.toml`, ...), docs, CI config (reverting a
  manifest would fake a `BUILD_ONLY` and desync linked dependencies);
- *production*: everything else, optionally narrowed by `--prod`.

**Runner config.** One table (`runnerCfgs` in `classify.go`) lists the files a
runner reads. Every revert variant runs with the merge-base version of
`pytest.ini`, `tox.ini`, `.coveragerc`, `setup.cfg`, `pyproject.toml`,
`package.json`, `tsconfig*.json` and the Vitest/Jest/Vite/Playwright config,
so a change cannot steer its own gate (dependencies come from the linked
install, not the manifest). `go.mod`, `go.work`, `conftest.py` and Vitest
setup files stay at head, because new dependencies and fixtures must resolve.
A changed line that can exclude, alias or stub tests (`addopts`, `-p`
plugins, a `[tool.pytest...]` section, `pytest_*` hooks, `"test"`/`"vitest"`
keys, a go.mod `replace`) is `runner_config_changed`, which `--fail-on` gates
by default; other changes are the review-only `runner_config_touched`.
A change that genuinely needs a runner-config change to make its tests run (a
new pytest plugin, a new Vitest setup key) therefore reads `BUILD_ONLY` (the
reverted variants run without it and do not build or collect) or `FLAGGED`
(`runner_config_changed` fired); `--fail-on none` and review are the way
through.

**The ladder.** All runs happen in one throwaway clone at head; each variant
is written over it and restored, and the tree must be clean between runs (a
test that writes into the tree is an `ERROR`). Cleanliness is judged without
git in the clone (see Safety).

1. *merge-base*: the touched packages/files at merge-base: the PASS_TO_PASS baseline.
2. *head*, twice: whole scope, then the targets (+ holdout + regression candidates).
3. *file revert*: production files back to merge-base, tests at head. A
   failure is confirmed by a second run before it counts.
4. *fine revert*, for targets whose test could not run in step 3:
   - Go: declaration level. Changed function bodies and values go back to
     base; new declarations and types stay; base-only helpers are re-added
     when their names are free; imports are fixed with `golang.org/x/tools/imports`.
   - TS/Python: hunk level. Every hunk goes back except import-only hunks and
     pure additions that open a new declaration: top-level, or an indented
     method, getter or nested def.
   - A test that passes here calls only new code (a helper) while the call site
     that mattered is reverted: `NOT_RED`.
5. *single-unit mutants* (last resort): each changed declaration or hunk
   reverted alone; for a change that only adds Go functions, each new function
   stubbed to zero results. RED if the test kills a mutant that builds;
   `BUILD_ONLY` if no mutant builds. If only unit reverts build and the test
   passes on each, that is `INCONCLUSIVE` (the units are named; they may be
   off the test's path). Passing every stub of the change's own new functions
   is `NOT_RED`.

In TS and Python a missing symbol is a runtime error, not a compile error.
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

## Detectors

All patterns live in one table per language (`patterns.go`).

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

## Isolation and runner handling

Test code is untrusted: it may come from an untrusted author or a coding agent.
Separate from the macOS sandbox profile, oxred enforces:

- **The caller's checkout is never touched.** The tree is a standalone `git
  clone --shared` (origin removed) inside a private run dir. It reads your
  object store through alternates and writes only its own `.git`. A worktree
  would not do: its `.git` file resolves your repository whatever
  `GIT_CEILING_DIRECTORIES` says, and a global `GIT_DIR` breaks tests that
  create their own repos. Changed paths are never written through a symlink.
  The run dir is deleted at exit only if it is a plain dir in `$TMPDIR` with
  oxred's prefix and marker file.
- **No git in the clone once tests run.** Test code can write the clone's
  `.git` (`core.fsmonitor`, `core.pager`, `diff.external`, filter drivers,
  `[include]`), and git started by oxred would run those commands as you,
  outside the sandbox. So git runs in the clone only for the clone and checkout,
  before any test. Afterwards the tree is compared to the head tree listed from
  your repo by hashing its files (content, mode, symlink targets); untracked
  files are matched against head's `.gitignore` files in a private repo under
  the run dir's `out/`, with no system or global git config.
- **Private environment.** `HOME`, `TMPDIR`, XDG dirs and npm/uv/pip caches
  live in the run dir. `go`, `node` and `python` are resolved to real binaries
  first (version-manager shims read `~/.config`). Credentials are dropped
  (names containing TOKEN, SECRET, PASSWORD, AUTH, ...; `GH_*`, `AWS_*`,
  `SSH_AUTH_SOCK`, `GIT_CONFIG*`), as are `GIT_DIR`-style variables. Go
  settings are passed explicitly (`GOENV=off`). Modules are downloaded before
  any test code runs, by `go mod download` with that same environment plus your
  `GOPROXY`/`GOSUMDB` (`GOPROXY=off` inside the test runs).
- **C toolchain for cgo.** On macOS, `CC`, `CXX` and `SDKROOT` are resolved
  once with `xcrun` outside the sandbox (values you set are kept), and clang's
  module cache goes to the run dir: the `/usr/bin/clang` shim cannot use its
  per-user caches inside the sandbox, which made each cgo build about 10x
  slower.
- **Go build cache, read-only.** Tests build with a private `GOCACHE` and
  `GOCACHEPROG` set to oxred itself: hits come from your `GOCACHE`, new
  entries go to the run dir and are deleted with it. Go trusts a cache entry by
  id and size, so a writable shared cache would let a test poison later builds.
- **Reports over a pipe.** pytest and Vitest write their report to fd 3, a pipe
  oxred reads; no report file sits where test code can rewrite it. A stream
  with more than one document, or from a runner killed by a signal, is an
  error, not a verdict.
- **Processes.** Commands run niced, in their own process group: SIGTERM to the
  group on timeout, SIGKILL 30 s later, leftovers killed after a normal exit.
- **One run at a time per user**: a lock file under the user cache dir,
  waited on with a message and a bound.

## Safety

The macOS sandbox itself enforces only the profile in `sandbox.go`:

On macOS, every test and parse command runs under `sandbox-exec` with this profile (`sandbox.go`):
- writes: the run dir and `/dev` only, and not the run dir's `out/` (the
  profiles themselves and the check-ignore repo live there);
- reads: denied under `/Users`, `/Volumes`, your per-user `/var/folders` dir,
  `/private/tmp`, `/private/var/tmp` and `$TMPDIR`; allowed back only for
  the run dir, `GOROOT`, the module cache, `GOCACHE` (read), the node and
  python installs (and every symlink on the way to them), oxred's own
  binary, your git object stores the clone borrows, and absolute symlink
  targets inside `--link` copies. System paths (`/usr`, `/System`,
  `/Library`, `/opt`, `/etc`) stay readable;
- network: no outbound connections except unix sockets inside the run dir
  and loopback to ports nothing on the host was listening on when the
  command started (a test's own `httptest` server or port-0 listener). The
  host's listeners (a browser's CDP port, databases, dev servers) are read
  with `netstat` before each command and denied; `--loopback-port` allows
  one back;
- Mach services: no Keychain (`SecurityServer`, `securityd`),
  LaunchServices, pasteboard or Apple Events; Apple Event sending and job
  creation are denied.

Where `sandbox-exec` is missing or cannot run (Linux; oxred itself
sandboxed), or with `--no-sandbox`, tests run anyway with a loud warning and
`"sandbox": "off: <reason>"` in the JSON. Use a container there if the code
is hostile.

## JSON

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

## Self-tests

```
./selftest.sh            # pins pytest and vitest + typescript in $TMPDIR/oxred-selftest
```

The self-test script needs `uv` when it has to build its pinned pytest virtualenv; Node and npm are needed when it has to install the pinned Vitest and TypeScript packages.

Throwaway fixture repos cover every verdict and every guard: each RED rung
(file, fine, mutant, stub); helper-only `NOT_RED` (Go and TS); `BUILD_ONLY` for
a new export, a new module and an arity change; `INCONCLUSIVE`; `PARTIAL` and
`--exempt`; `FLAKY`, `UNSTABLE_ON_BASE`, `REGRESSION`, `FLAGGED`,
`NO_PROD_CHANGE`, `UNSUPPORTED` (Swift; Fuzz/Example; `TestCase`; `it.each`),
`USAGE`, `ERROR` on a dirty tree; a rename; runner config from base; a Python
bank of small attempts, one per cheat pattern; and the safety guards: env
scrub, private HOME, timeout and process-group kill, `--link` copies, symlink
paths, planted git config in the clone, a forged runner report, the read-only
Go build cache, sandbox denial of writes, reads under your home, the network,
host loopback listeners and the Keychain, a linked worktree as `--repo`. A missing runner fails the suite.

## Limits

- One reverted variant per rung: a test that fails on base only through a
  timing-dependent path can read `UNSTABLE_ON_BASE`.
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
- No diff-scoped mutation testing (gremlins, Stryker): the fine revert and
  single-unit mutants stand in for the gate's narrower question.
- Go is addressed per top-level test function (`-run ^(TestA|TestB)$`): a
  changed subtest makes its whole parent test the target. pytest parameters
  and Go subtests fold onto their declaration.
- TS/Python have no stub rung: a pure-addition change whose tests only reach
  the new code reads `BUILD_ONLY`.
- A test can fingerprint the revert (hash the production file, `git status`,
  mtimes) and fail on purpose. The base runner config closes the config route,
  and the clone has no remote, but test code is code: a determined author can
  still fake a RED. Holdout tests and review are the counter.
- A test process can leave the process group (`setsid`) and outlive the
  timeout; the sandbox still confines what it can touch.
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
  the rest of the system. File metadata (not content) of the dirs above the
  allowed paths is readable.
- A private Go module that needs your git credentials (`~/.gitconfig`, an ssh
  agent) to download is not fetched: `go mod download` runs with the test
  environment. Have it in the module cache first.
- No real Python PR has been run under the sandbox yet; the Python paths are
  covered by fixtures only.
- `--python` pointing at a virtualenv with an editable install of the repo
  imports the caller's checkout and bypasses every revert; only a `--link`ed
  venv is repointed at the clone. Pass the venv with `--link .venv`.
- A repo pinning a newer Go toolchain gets it through the pre-sandbox `go mod
  download` (the caller's `GOTOOLCHAIN` is kept); that path is not covered by
  a fixture.
- The diff-side unaddressable-test check matches assertion lines; an edit to a
  non-assert line of such a test is not seen.
- An incomplete declaration-level revert (one file could not be reverted)
  sends passing tests on to the mutants instead of `NOT_RED`.

## Prior art and credits

Ideas, not code, came from:

- **SWE-bench**: the FAIL_TO_PASS / PASS_TO_PASS framing.
- **citrustudio/fail-to-pass**: head tests over the base snapshot, and assertion-level failure evidence from structured Go and Vitest output.
- **proofcheck**: undo production hunks and see which ones the tests depend on; oxred's fine revert and single-unit mutants use the idea, but a base that does not compile never counts as fail-to-pass here.
- **narc**: the cheat-rule vocabulary: skip-added, test-deleted, assertion-weakened, tautology, test-env-branch, error-swallowed and hardcoded-answer.
- **Mutation testing** (`gremlins`, `cargo-mutants --in-diff`, `Stryker`): diff-scoped mutation as the model for the single-unit mutants.

## License

Apache-2.0.
