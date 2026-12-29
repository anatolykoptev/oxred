# Safety and isolation

Test code is untrusted: it may come from an untrusted author or a coding agent.
Separate from the macOS sandbox profile, oxred enforces:

- **The caller's checkout is never touched.** The tree is a standalone `git
  clone --shared` (origin removed) inside a private run directory. It reads the
  object store through alternates and writes only its own `.git`. A worktree
  would not do: its `.git` file resolves the caller's repository whatever
  `GIT_CEILING_DIRECTORIES` says, and a global `GIT_DIR` breaks tests that
  create their own repositories. Changed paths are never written through a symlink.
  To revert an added link, oxred checks its exact Git target and permits only
  a direct relative reference to tracked content inside the tree. It unlinks
  just that entry and restores it from the head blob without replacing an
  unexpected file. Parent links and attempts to write through the link still fail.
  The run directory is deleted at exit only if it is a plain directory in `$TMPDIR` with
  oxred's prefix and marker file.
- **No git in the clone once tests run.** Test code can write the clone's
  `.git` (`core.fsmonitor`, `core.pager`, `diff.external`, filter drivers,
  `[include]`), and git started by oxred would run those commands as the caller,
  outside the sandbox. So git runs in the clone only for the clone and checkout,
  before any test. Afterwards the tree is compared to the head tree listed from
  the caller's repository by hashing its files (content, mode, symlink targets); untracked
  files are matched against head's `.gitignore` files in a private repository under
  the run directory's `out/`, with no system or global git config.
- **Private environment.** `HOME`, `TMPDIR`, XDG directories and npm/uv/pip caches
  live in the run directory. `go`, `node`, `python` and `cargo` are resolved to real binaries
  first (version-manager shims read user configuration). The environment scrub is name-based: it drops a variable whose upper-cased name
  contains `TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `CREDENTIAL`, `AUTH`, `API_KEY`,
  `PRIVATE_KEY` or `ACCESS_KEY`; whose name starts with `AWS_`, `GH_` or `GIT_CONFIG`;
  or whose name is exactly `SSH_AUTH_SOCK`. Values whose names do not match, such as
  `DATABASE_URL` or a `*_DSN` variable, pass through. `GIT_DIR`-style variables are
  dropped as well. Go
  settings are passed explicitly (`GOENV=off`). Modules are downloaded before
  any test code runs, by `go mod download` with that same environment plus the caller's
  `GOPROXY`/`GOSUMDB` (`GOPROXY=off` inside the test runs).
- **C toolchain for cgo.** On macOS, `CC`, `CXX` and `SDKROOT` are resolved
  once with `xcrun` outside the sandbox (values the caller set are kept), and clang's
  module cache goes to the run directory: the `/usr/bin/clang` shim cannot use its
  per-user caches inside the sandbox, which made each cgo build about 10x
  slower.
- **Go build cache, read-only.** Tests build with a private `GOCACHE` and
  `GOCACHEPROG` set to oxred itself: hits come from the caller's `GOCACHE`, new
  entries go to the run directory and are deleted with it. Go trusts a cache entry by
  id and size, so a writable shared cache would let a test poison later builds.
- **Cargo build environment.** The sandbox denies reads under the caller's home
  by default; `CARGO_HOME` and `RUSTUP_HOME` (and the resolved `cargo`/`rustc`)
  are read-only allow-backs, because cargo's registry cache and toolchain live
  there. `CARGO_TARGET_DIR` is pointed at the run directory unless the caller set
  an absolute one, so build artifacts never land in the worktree. `cargo fetch`
  warms the registry before any test runs, the way `go mod download` warms the
  module cache.
- **Reports over a pipe.** pytest and Vitest write their report to fd 3, a pipe
  oxred reads; no report file sits where test code can rewrite it. A stream
  with more than one document, or from a runner killed by a signal, is an
  error, not a verdict.
- **Report text is terminal-safe.** The human report of a run and the JSON payloads (the run report, `recheck --json` and `stats --json`) drop control and format characters from every string where they are written, keeping newlines and tabs, so text that a test or a remote printed cannot inject terminal escapes. Diagnostics that a subcommand prints to stderr are outside this filter. The in-memory report stays raw; the history stores selected fields, and its `reason` is a separately scrubbed line.
- **The coverage run is a test run.** Its commands go through the same
  sandboxed exec path as every test command (process group, private env,
  timeout), and the tree is verified clean after them: a test that wrote
  into the clone during a coverage run is an ERROR. But its profiles and
  reports are plain files in the run directory — unlike the verdict reports
  over the pipe, they sit where test code can rewrite them: code that
  outlives its runner (an `atexit` hook, a late signal handler) can replace
  a report with a symlink, a FIFO, a giant file or hostile content. Before
  any report is read, oxred derives the sorted changed lines from the git
  diff. A report parser is only an intersection filter: report keys are
  exact-matched against keys built from trusted data (the diff path,
  `go.mod` and oxred's own clone root), never joined, cleaned, resolved,
  statted or opened; blocks and JSON arrays are tested against those
  changed lines as they stream by, with no report-sized blocks, slices or
  maps retained. Istanbul statement bookkeeping is capped by the file's
  changed-line count. Read plus parse share one wall-clock budget; expiry
  makes coverage unavailable, while cancellation of oxred itself remains
  "interrupted". Reports are read through one bounded reader: the path's
  parent must resolve inside the run directory, the open is
  `O_NOFOLLOW|O_NONBLOCK`, the open file descriptor must be a regular
  file, and the read stops at 64 MiB. `EvalSymlinks(Dir(path))` followed
  by `OpenFile(path)` is still a TOCTOU window, but using it needs a
  process that escaped the runner's process-group cleanup. Coverage
  Reasons are fixed strings or counts, never report content or test-tool
  output. A forged report can therefore only mislead the review-only
  coverage result — it can also hide uncovered lines, so `--fail-on
  uncovered_change` is not a trustworthy gate against a hostile author.
- **Processes.** Commands run niced, in their own process group: SIGTERM to the
  group on timeout, SIGKILL 30 s later, leftovers killed after a normal exit.
- **A bounded queue of runs per user**: a lock file under the user cache
  directory is the mutex over a ticket queue; `OXRED_SLOTS` (default 2) slot
  files (`lock.0`..`lock.N-1`, each an flock) gate the parallel runs. A locked
  ticket records the run state and a digest of the shared Git directory.
  See [slot scheduling](cli.md#environment) for admission order.
  The wait includes the queue mutex and is bounded by `OXRED_LOCK_WAIT`.
  A crashed run's ticket is reaped even when its PID is reused, and a crashed holder's slot is released by the kernel, so
  neither wedges the queue.

## The macOS sandbox profile

On macOS, every test and parse command runs under `sandbox-exec` with the profile in `sandbox.go`. The profile starts from `(allow default)` and then lists denials; the last matching rule wins:

- writes: the run directory and `/dev` only, and not the run directory's `out/` (the
  profiles themselves and the check-ignore repository live there);
- reads: denied under `/Users`, `/Volumes`, the caller's per-user temporary directory,
  `/private/tmp`, `/private/var/tmp` and `$TMPDIR`; allowed back only for
  the run directory, `GOROOT`, the module cache, `GOCACHE` (read), the node and
  Python installations (and every symlink on the way to them), oxred's own
  binary, the git object stores the clone borrows, and absolute symlink
  targets inside `--link` copies. System paths (`/usr`, `/System`,
  `/Library`, `/opt`, `/etc`) stay readable;
- network: no outbound connections except unix sockets inside the run directory
  and loopback to ports nothing on the host was listening on when the
  command started (a test's own `httptest` server or port-0 listener). The
  host's listeners (a browser control port, databases, development servers) are read
  with `netstat` before each command and denied. If either protocol returns no usable
  listener information, only ports explicitly allowed by `--loopback-port` are reachable on loopback;
- Mach services: no Keychain (`SecurityServer`, `securityd`),
  LaunchServices, pasteboard or Apple Events; Apple Event sending and job
  creation are denied.

### What is not confined

Because the profile starts from `(allow default)`, operations it does not deny remain open. In particular, test code can still:

- signal same-user processes;
- bind and listen on sockets (the profile filters outbound connections, not listeners);
- look up Mach services other than the denied names above.

Where `sandbox-exec` is missing or cannot run (Linux; oxred itself
sandboxed), or with `--no-sandbox`, tests run anyway with a loud warning and
`"sandbox": "off: <reason>"` in the JSON. Use a container there if the code
is hostile.
