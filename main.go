// SPDX-License-Identifier: Apache-2.0

// Command oxred proves that a change's new or changed tests guard its
// production change (FAIL_TO_PASS), keep old tests passing (PASS_TO_PASS),
// and reports diff-level test-cheating patterns beside the verdict.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

const usageText = `oxred: do a change's new tests fail on the code before the change?

usage: oxred [--repo DIR] (--pr N | --base REF --head REF) [flags]
       oxred stats [--history PATH] [--since DATE] [--repo R] [--agent NAME] [--pr OWNER/NAME#N] [--json] [--import DIR] [--import-owner OWNER]
       oxred recheck [--history PATH] [--since DATE] [--repo R] [--max N] [--dry-run] [--json]

Revisions: --base and --head are any commits; the check runs from
merge-base(base, head) to head. --pr N asks gh for the PR's base and head.

flags:
`

func main() {
	if len(os.Args) > 1 && os.Args[1] == goCacheProgCmd { // see gocacheprog.go
		os.Exit(goCacheProg(os.Args[2:], os.Stdin, os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "recheck" {
		os.Exit(recheckMain(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "stats" {
		os.Exit(statsMain(os.Args[2:], os.Stdout, os.Stderr))
	}
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	return runMain(args, stdout, stderr, runMeta{})
}

// runMeta is history metadata a caller other than the command line sets: the
// recheck link of a re-run.
type runMeta struct {
	trigger, prevHead string
	// repo and pr, when set, are the identity recheck planned the run under;
	// the record carries them instead of the checkout's origin and --pr.
	repo string
	pr   int
}

// runFlagVals holds the flag values that are not plain fields of options.
type runFlagVals struct {
	prod, links, exempt, vargs, lports multi
	publish                            multi
	failOn, historyFile, progressFile  string
	noHistory                          bool
}

// newRunFlagSet registers every run flag. runMain parses with it and the
// replay of a stored argv (rerunArgs) reads the flag table from it, so there
// is one list of flags.
func newRunFlagSet(o *options, v *runFlagVals, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("oxred", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprint(out, usageText); fs.PrintDefaults() }
	fs.StringVar(&o.repo, "repo", ".", "git checkout or linked worktree to check (never modified; a throwaway shared clone is used)")
	fs.IntVar(&o.pr, "pr", 0, "pull request number (needs gh)")
	fs.StringVar(&o.base, "base", "", "base revision")
	fs.StringVar(&o.head, "head", "", "head revision")
	fs.StringVar(&o.prTitle, "title", "", "pull request title for the policy stage's title rules and exempt markers, for a --base/--head run (--pr resolves it from GitHub and rejects --title)")
	fs.Var(&v.prod, "prod", "narrow the production set to this path or dir (repeatable; default: every changed non-test file)")
	fs.Var(&v.links, "link", "NAME[=SRC]: copy SRC (default REPO/NAME) into the clone, e.g. node_modules or .venv (repeatable; APFS clone/reflink when possible)")
	fs.StringVar(&o.holdout, "holdout", "", "dir of held-out test files (repo-relative layout) copied in at head only; they must pass both head runs")
	fs.Var(&v.exempt, "exempt", "test id or name the orchestrator exempts from the RED requirement (repeatable, echoed in the JSON)")
	fs.Var(&v.vargs, "vitest-arg", "extra argument for vitest run (repeatable)")
	fs.StringVar(&o.python, "python", "", "python interpreter for pytest (default: .venv/bin/python inside the clone, else the repository's .venv/bin/python, else python3)")
	fs.StringVar(&o.goTags, "go-tags", "", "build tags for go test")
	fs.StringVar(&o.jsRoot, "js-root", ".", "repo-relative dir where vitest runs (holds node_modules)")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "timeout per test command (TERM to the process group, KILL 30s later)")
	fs.IntVar(&o.maxMutants, "max-mutants", 16, "cap on single-unit reverts in the last fallback and on the line mutants of the changed Go lines (each pass capped separately)")
	fs.StringVar(&v.failOn, "fail-on", "runner_config_changed", "findings that turn a RED into FLAGGED (exit 18): comma list of detectors, or none")
	fs.StringVar(&v.progressFile, "progress-jsonl", "", "write bounded diagnostic stage events to a new absolute file in an owner-private directory (no arguments or test output)")
	fs.StringVar(&o.jsonOut, "json", "", "write the JSON summary to this file instead of stdout")
	fs.BoolVar(&o.noP2P, "no-p2p", false, "skip the merge-base PASS_TO_PASS run: turns off the REGRESSION gate and the runner-side unidentified-test check (the report explains which gates are off)")
	fs.BoolVar(&o.noCoverage, "no-coverage", false, "skip the coverage run of the changed lines")
	fs.BoolVar(&o.noLineMutants, "no-line-mutants", false, "skip the line mutant pass of the changed Go production lines")
	fs.Var(&v.lports, "loopback-port", "allow test code to reach this loopback port under the sandbox (repeatable; by default ports with no host listener are open)")
	fs.BoolVar(&o.noSandbox, "no-sandbox", false, "run test code without sandbox-exec (macOS); the JSON records sandbox: off")
	fs.StringVar(&v.historyFile, "history", "", "append a one-line record of this run to this JSONL file (default: $OXRED_HISTORY, else the OS state directory); read it with `oxred stats`")
	fs.Var(&v.publish, "publish", "path a wrapper will publish this run's report to after it finishes; refused when it aliases the history file (repeatable; for wrappers such as the GitHub Action)")
	fs.StringVar(&o.agent, "agent", "", "who wrote the PR (free text, e.g. qwen4, devin, opus, human): recorded in the history; `oxred stats --agent` filters on it")
	fs.BoolVar(&v.noHistory, "no-history", false, "do not record this run in the history")
	fs.BoolVar(&o.keep, "keep", false, "keep the run dir (clone, outputs, private HOME) and report it as run_dir (debugging)")
	return fs
}

func runMain(args []string, stdout, stderr io.Writer, meta runMeta) int {
	o := &options{args: append([]string(nil), args...), trigger: meta.trigger, prevHead: meta.prevHead, recordRepo: meta.repo, recordPR: meta.pr}
	if wd, err := os.Getwd(); err == nil {
		o.cwd = wd
	}
	var fv runFlagVals
	fs := newRunFlagSet(o, &fv, stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitCodes["USAGE"]
	}
	o.prod, o.links, o.exempt, o.vitestArgs = fv.prod, fv.links, fv.exempt, fv.vargs
	for _, v := range fv.lports {
		for _, p := range strings.Split(v, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || n < 1 || n > 65535 {
				fmt.Fprintf(stderr, "oxred: --loopback-port %q: use a port number from 1 to 65535\n", p)
				return exitCodes["USAGE"]
			}
			o.loopbackPorts = append(o.loopbackPorts, n)
		}
	}
	fo, err := parseFailOn(fv.failOn)
	if err != nil {
		fmt.Fprintln(stderr, "oxred:", err)
		return exitCodes["USAGE"]
	}
	o.failOn = fo
	if fs.NArg() > 0 || (o.pr == 0 && (o.base == "" || o.head == "")) || (o.pr > 0 && (o.base != "" || o.head != "")) {
		fmt.Fprintln(stderr, "oxred: give --pr N, or both --base and --head")
		fs.Usage()
		return exitCodes["USAGE"]
	}
	// Whether --title was given, not whether its value is non-empty: --pr N
	// --title= (an explicitly empty title) is the same usage error as --pr N
	// --title=foo. An empty --title on a --base/--head run stays "no title".
	titleSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "title" {
			titleSet = true
		}
	})
	if o.pr > 0 && titleSet {
		fmt.Fprintln(stderr, "oxred: --title is for --base/--head runs: --pr resolves the title from GitHub")
		return exitCodes["USAGE"]
	}
	if msg := repoNotAPath(o.repo); msg != "" {
		fmt.Fprintln(stderr, "oxred:", msg)
		return exitCodes["USAGE"]
	}
	abs, err := filepath.Abs(o.repo)
	if err != nil {
		fmt.Fprintln(stderr, "oxred:", err)
		return exitCodes["USAGE"]
	}
	o.repo = abs
	if refuseAliasedPaths(o.jsonOut, fv.historyFile, fv.noHistory, stderr, fv.publish...) {
		return exitCodes["USAGE"]
	}
	progress, err := openProgress(fv.progressFile, o.jsonOut, fv.historyFile, fv.publish)
	if err != nil {
		fmt.Fprintln(stderr, "oxred:", err)
		return exitCodes["USAGE"]
	}
	defer progress.close()
	scope := progressScope{p: progress, stage: "lock"}
	finish := func(n int) int { progressScope{p: progress, stage: "finish"}.emit("run", "end", &n); return n }
	scope.emit("stage", "begin", nil)
	unlock, slot, err := lockHost(stderr, o.repo)
	scope.emit("stage", "end", nil)
	if err != nil {
		fmt.Fprintln(stderr, "oxred: lock:", err)
		if !fv.noHistory {
			rep := &report{Tool: "oxred", Verdict: "ERROR", ExitCode: exitCodes["ERROR"], ReasonClass: classEnvSetup, brief: briefLock}
			recordRun(stderr, fv.historyFile, o, rep)
		}
		return finish(exitCodes["ERROR"])
	}
	defer unlock()
	if refuseHeldSlot(slot, fv.historyFile, fv.noHistory, stderr) {
		return finish(exitCodes["USAGE"])
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if progress != nil {
		ctx = context.WithValue(ctx, progressKey{}, scope)
	}
	rep, err := run(ctx, o)
	if err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			rep.Verdict, rep.ExitCode = "USAGE", exitCodes["USAGE"]
		} else {
			rep.Verdict, rep.ExitCode = "ERROR", exitCodes["ERROR"]
			rep.ReasonClass, rep.brief = classifyError(ctx, err)
		}
		rep.Error = err.Error()
	}
	b, merr := finalReport(ctx, rep)
	writeHuman(stderr, rep)
	if merr != nil {
		fmt.Fprintln(stderr, "oxred:", merr)
	}
	code := rep.ExitCode
	switch {
	case b == nil:
		code = exitCodes["ERROR"]
	case o.jsonOut != "":
		if err := os.WriteFile(o.jsonOut, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(stderr, "oxred:", err)
			code = exitCodes["ERROR"]
		}
	default:
		fmt.Fprintln(stdout, string(b))
	}
	// History goes last: creating its directory must not change whether the
	// summary write above succeeds, and it never changes the exit code.
	if !fv.noHistory && rep.Verdict != "USAGE" {
		recordRun(stderr, fv.historyFile, o, rep)
	}
	return finish(code)
}

// refuseAliasedPaths prints one USAGE message and returns true when --json, a
// --publish path, or the host lock (the lock file or a run slot file) names
// the same file as the history: --json truncates its file and a wrapper
// publishes over --publish, so neither may be the history, and the run flocks
// the history file (withHistory) and the host lock (lockHost), so one inode
// for both would block the run on its own lock.
func refuseAliasedPaths(jsonOut, historyFlag string, noHistory bool, stderr io.Writer, publish ...string) bool {
	if noHistory {
		return false
	}
	hp, err := historyPath(historyFlag)
	if err != nil {
		return false
	}
	if jsonOut != "" && samePath(jsonOut, hp) {
		fmt.Fprintf(stderr, "oxred: --json and the history file are the same file (%s); give them different paths or use --no-history\n", hp)
		return true
	}
	for _, p := range publish {
		if p != "" && samePath(p, hp) {
			fmt.Fprintf(stderr, "oxred: --publish and the history file are the same file (%s); give them different paths or use --no-history\n", hp)
			return true
		}
	}
	if lp, lerr := lockPath(); lerr == nil {
		// The lock file and every run slot file lock.<i> are flocked by the run.
		files := []string{lp}
		for i := 0; i < lockSlots(); i++ {
			files = append(files, fmt.Sprintf("%s.%d", lp, i))
		}
		for _, f := range files {
			if samePath(hp, f) {
				refuseHistoryAtLock(stderr, hp)
				return true
			}
		}
	}
	return false
}

// refuseHistoryAtLock prints the USAGE message for a history path that is a
// host lock file; both alias checks use it so the wording lives in one place.
func refuseHistoryAtLock(stderr io.Writer, hp string) {
	fmt.Fprintf(stderr, "oxred: --history and the host lock are the same file (%s); give them different paths or use --no-history\n", hp)
}

// refuseHeldSlot prints the same USAGE message as refuseAliasedPaths and
// returns true when the history path names a held slot or ticket.
// refuseAliasedPaths runs before any slot file may exist, so on a
// case-insensitive volume it cannot see a history path such as LOCK.0 naming
// lock.0; now that the held slot exists, os.SameFile can.
func refuseHeldSlot(held []*os.File, historyFlag string, noHistory bool, stderr io.Writer) bool {
	if noHistory || len(held) == 0 {
		return false
	}
	hp, err := historyPath(historyFlag)
	if err != nil {
		return false
	}
	hpInfo, err := os.Stat(hp)
	if err != nil {
		return false
	}
	for _, f := range held {
		if info, err := f.Stat(); err == nil && os.SameFile(info, hpInfo) {
			refuseHistoryAtLock(stderr, hp)
			return true
		}
	}
	return false
}

// lockPath is one fixed path per user (not under TMPDIR: agent shells get
// per-session TMPDIRs, and two runs there would not serialise).
// OXRED_LOCK overrides it (self-tests use their own).
func lockPath() (string, error) {
	if p := os.Getenv("OXRED_LOCK"); p != "" {
		return p, nil
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "oxred", "lock"), nil
}

// lockWait bounds the wait for another run; OXRED_LOCK_WAIT overrides it.
// The wait is measured from arrival, before the first attempt at a slot.
func lockWait() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("OXRED_LOCK_WAIT")); err == nil {
		return d
	}
	return 30 * time.Minute
}

// defaultLockSlots is how many runs may hold the host lock at once when
// OXRED_SLOTS is unset or unusable.
const defaultLockSlots = 2

// lockSlots counts the runs that may hold host slots at once; OXRED_SLOTS
// overrides it. An unset or invalid value means the default.
func lockSlots() int {
	if n, err := strconv.Atoi(os.Getenv("OXRED_SLOTS")); err == nil && n >= 1 {
		return n
	}
	return defaultLockSlots
}

// lockPollInterval is how often a waiting run rechecks the queue. A var so
// tests can shrink it.
var lockPollInterval = 2 * time.Second

// queueDir is the ticket directory beside the lock file.
func queueDir(lock string) string { return lock + ".queue" }

// mutexTick is how often a run retries the queue mutex, which is only ever
// held for a few directory operations.
const mutexTick = 20 * time.Millisecond

// errMutexTimeout means the queue mutex stayed held past the wait deadline.
var errMutexTimeout = errors.New("queue mutex busy")

// Worktrees share the Git common directory. Only a digest is stored in
// tickets. Unknown repositories and legacy tickets retain FIFO priority.
func queueProject(repo string) string {
	if repo == "" || lockSlots() == 1 {
		return ""
	}
	// Even a nonblocking slot attempt needs a project identity.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	common, err := gitOut(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(canonPath(common)))
	return string(sum[:])
}

// The host mutex serializes ticket creation and admission. Keep a project's
// ticket locked through the run so the same crash recovery covers active
// and waiting runs. The separate slot flock remains the hard capacity limit.
func lockHost(stderr io.Writer, repo ...string) (unlock func(), files []*os.File, err error) {
	project := ""
	if len(repo) > 0 {
		project = queueProject(repo[0])
	}
	wait := lockWait()
	deadline := time.Now().Add(wait)
	p, err := lockPath()
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, nil, err
	}
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		return nil, nil, err
	}
	busy := func() error {
		return fmt.Errorf("all %d oxred run slots are busy (%s); gave up after %s: wait for a run to finish or raise OXRED_LOCK_WAIT", lockSlots(), p, wait)
	}
	mu, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, nil, err
	}
	if err := lockMutex(mu, deadline); err != nil {
		mu.Close()
		if errors.Is(err, errMutexTimeout) {
			return nil, nil, busy()
		}
		return nil, nil, err
	}
	ticket, tf, err := takeTicket(qd)
	if err == nil && project != "" {
		if _, err = tf.WriteString("W" + project); err != nil {
			_ = os.Remove(tf.Name())
			tf.Close()
		}
	}
	_ = syscall.Flock(int(mu.Fd()), syscall.LOCK_UN)
	if err != nil {
		mu.Close()
		return nil, nil, err
	}
	drop := func() { _ = os.Remove(filepath.Join(qd, ticket)); tf.Close(); mu.Close() }
	said := false
	for {
		held, herr := tryHeadSlot(p, qd, mu, tf, ticket, project, deadline)
		if errors.Is(herr, errMutexTimeout) {
			drop()
			return nil, nil, busy()
		}
		if herr != nil {
			drop()
			return nil, nil, herr
		}
		if held != nil {
			if project == "" {
				_ = os.Remove(tf.Name())
			}
			return func() {
				if project != "" {
					_ = os.Remove(tf.Name())
				}
				held.Close()
				tf.Close()
				mu.Close()
			}, []*os.File{held, tf}, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			drop()
			return nil, nil, busy()
		}
		if !said {
			fmt.Fprintf(stderr, "oxred: waiting for an oxred run slot (lock %s, up to %s)\n", p, wait)
			said = true
		}
		time.Sleep(min(lockPollInterval, remaining))
	}
}

// marshalReport is the one writer of machine-readable JSON (the run report,
// recheck and stats output): everything oxred prints as JSON leaves through it.
//
// The text of a report includes untrusted compiler/test-runner output, so the
// bytes are made terminal-safe here, at the writer, as writeHuman does for the
// human report; in-memory data stays raw (classification, the repeated-error
// key and the history read the raw text).
//
// sanitiseJSON is many-to-one on object keys too, so after sanitising the
// document is checked for two keys of one object collapsing to the same
// string: a collision is an error, never a silent overwrite.
func marshalReport(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	b, err = sanitiseJSON(b)
	if err != nil {
		return nil, err
	}
	if err := rejectDuplicateKeys(b); err != nil {
		return nil, err
	}
	return b, nil
}

// finalReport marshals the run report. When it cannot be written as built
// (object keys collide after sanitising), the run ends as ERROR and the report
// is replaced, in place, by one made of the run's identity and the error only:
// no field holding keys derived from the input (per-run unit errors, holdout
// tests) survives, so the printed verdict, the --json file, the history row and
// the exit code agree. The error is returned beside the reduced report; the
// bytes are nil only when even that cannot be written.
func finalReport(ctx context.Context, rep *report) ([]byte, error) {
	b, err := marshalReport(rep)
	if err == nil {
		return b, nil
	}
	class, brief := classifyError(ctx, err)
	*rep = report{
		Tool:        rep.Tool,
		Repo:        rep.Repo,
		BaseRef:     rep.BaseRef,
		Head:        rep.Head,
		MergeBase:   rep.MergeBase,
		Verdict:     "ERROR",
		ExitCode:    exitCodes["ERROR"],
		ReasonClass: class,
		Error:       err.Error(),
		DurationS:   rep.DurationS,
		Sandbox:     rep.Sandbox,
		Gates:       rep.Gates,
		RunDir:      rep.RunDir,
		stage:       rep.stage,
		brief:       brief,
	}
	reduced, rerr := marshalReport(rep)
	if rerr != nil {
		return nil, rerr
	}
	return reduced, err
}

// rejectDuplicateKeys refuses a sanitised JSON document whose any object
// (at any depth, inside arrays included) holds the same key twice: after
// sanitiseJSON those keys are indistinguishable to a consumer decoding the
// document. It walks the token stream with a per-object seen-set.
func rejectDuplicateKeys(b []byte) error {
	type frame struct {
		isObject  bool
		expectKey bool
		seen      map[string]bool
	}
	var stack []frame
	top := func() *frame {
		if len(stack) == 0 {
			return nil
		}
		return &stack[len(stack)-1]
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("sanitise report: %w", err)
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				stack = append(stack, frame{isObject: true, expectKey: true, seen: map[string]bool{}})
			case '[':
				stack = append(stack, frame{})
			case '}', ']':
				stack = stack[:len(stack)-1]
				if f := top(); f != nil && f.isObject {
					f.expectKey = true // the nested value just ended
				}
			}
			continue
		}
		f := top()
		if f == nil || !f.isObject {
			continue
		}
		if !f.expectKey {
			f.expectKey = true // a value string, number, bool or null just ended
			continue
		}
		s, ok := tok.(string)
		if !ok {
			continue // a key that is not a string cannot come from json.MarshalIndent
		}
		if f.seen[s] {
			return fmt.Errorf("sanitise report: object key %q: keys collided after sanitising", s)
		}
		f.seen[s] = true
		f.expectKey = false
	}
}

// sanitiseJSON applies terminalSafe to every string literal of a JSON
// document, keys and values alike, keeping key order and indentation. A
// literal that does not decode is an error: the raw bytes are never passed on.
func sanitiseJSON(b []byte) ([]byte, error) {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		if b[i] != '"' {
			out = append(out, b[i])
			i++
			continue
		}
		j := i + 1
		for ; j < len(b) && b[j] != '"'; j++ {
			if b[j] == '\\' {
				j++ // skip the escaped byte
			}
		}
		if j >= len(b) {
			return nil, errors.New("sanitise report: unterminated string literal")
		}
		var s string
		if err := json.Unmarshal(b[i:j+1], &s); err != nil {
			return nil, fmt.Errorf("sanitise report: %w", err)
		}
		lit, err := json.Marshal(terminalSafe(s))
		if err != nil {
			return nil, fmt.Errorf("sanitise report: %w", err)
		}
		out = append(out, lit...)
		i = j + 1
	}
	return out, nil
}

// lockMutex takes the queue mutex without blocking past the deadline: an
// older binary holds the same file for a whole run, and a stopped holder
// must not stretch the wait beyond OXRED_LOCK_WAIT.
func lockMutex(mu *os.File, deadline time.Time) error {
	for first := true; ; first = false {
		if !first && !time.Now().Before(deadline) {
			return errMutexTimeout
		}
		err := syscall.Flock(int(mu.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		time.Sleep(min(mutexTick, max(time.Until(deadline), 0)))
	}
}

// Choose and mark the winner under the same mutex, including when
// multiple slots become available between polls.
func tryHeadSlot(p, qd string, mu, tf *os.File, ticket, project string, deadline time.Time) (*os.File, error) {
	if err := lockMutex(mu, deadline); err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Flock(int(mu.Fd()), syscall.LOCK_UN) }()
	// Reserve capacity before scanning. A concurrent release must not
	// let a stale priority decision claim the newly freed slot.
	slot, err := takeSlot(p)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !queueTurn(qd, ticket, project) {
		slot.Close()
		return nil, nil
	}
	if project != "" {
		if _, err = tf.WriteAt([]byte("A"), 0); err != nil {
			slot.Close()
			return nil, err
		}
	}
	return slot, err
}

// takeSlot opens the slot files in order and flocks the first one free;
// EWOULDBLOCK means every slot is busy.
func takeSlot(p string) (*os.File, error) {
	for i := 0; i < lockSlots(); i++ {
		f, err := os.OpenFile(fmt.Sprintf("%s.%d", p, i), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
	}
	return nil, syscall.EWOULDBLOCK
}

// queueTicket is one valid queue entry.
type queueTicket struct {
	name string
	seq  int
}

// readTickets lists the valid tickets oldest first. It is the one reader of
// the queue directory: sequencing, head selection and reaping all use it, so
// a stray file (a .DS_Store, a leftover from another tool) is ignored by all
// three and the order is numeric, never lexical.
func readTickets(qd string) ([]queueTicket, error) {
	entries, err := os.ReadDir(qd)
	if err != nil {
		return nil, err
	}
	var out []queueTicket
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if seq, _, ok := parseTicket(e.Name()); ok {
			out = append(out, queueTicket{name: e.Name(), seq: seq})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out, nil
}

// takeTicket creates this run's ticket under the queue mutex and flocks it,
// so a reaper (which also runs under the mutex) never sees a live ticket
// unlocked. The run keeps the returned file open while it is queued.
func takeTicket(qd string) (string, *os.File, error) {
	tickets, err := readTickets(qd)
	if err != nil {
		return "", nil, err
	}
	seq := 1
	if n := len(tickets); n > 0 {
		seq = tickets[n-1].seq + 1
	}
	name := fmt.Sprintf("%08d-%d", seq, os.Getpid())
	path := filepath.Join(qd, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, err
	}
	// A restrictive umask must not leave a ticket other runs cannot open.
	err = f.Chmod(0o600)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", nil, err
	}
	return name, f, nil
}

// queueTurn prefers the oldest waiter whose project has no active slot.
// When all waiting projects are running, the oldest waiter gets spare
// capacity. Never count an unlocked ticket, even if its PID was reused.
func queueTurn(qd, mine, project string) bool {
	tickets, err := readTickets(qd)
	if err != nil {
		return false
	}
	active := map[string]bool{}
	type waiter struct{ name, project string }
	var waiting []waiter
	// Preserve our position even if the ticket was unlinked while waiting.
	seq, _, _ := parseTicket(mine)
	inserted := false
	for _, t := range tickets {
		if !inserted && t.seq >= seq {
			waiting = append(waiting, waiter{mine, project})
			inserted = true
		}
		if t.name == mine {
			continue
		}
		path := filepath.Join(qd, t.name)
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			_ = os.Remove(path)
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			var record [1 + sha256.Size]byte
			key := ""
			if _, err := io.ReadFull(f, record[:]); err == nil {
				key = string(record[1:])
			}
			if key != "" && record[0] == 'A' {
				active[key] = true
			} else {
				waiting = append(waiting, waiter{t.name, key})
			}
		}
		f.Close()
	}
	if !inserted {
		waiting = append(waiting, waiter{mine, project})
	}
	for _, w := range waiting {
		if !active[w.project] {
			return w.name == mine
		}
	}
	return waiting[0].name == mine
}

// parseTicket splits a ticket name into its sequence number and pid.
func parseTicket(name string) (seq, pid int, ok bool) {
	i := strings.IndexByte(name, '-')
	if i <= 0 {
		return 0, 0, false
	}
	seq, err1 := strconv.Atoi(name[:i])
	pid, err2 := strconv.Atoi(name[i+1:])
	if err1 != nil || err2 != nil || seq <= 0 || pid <= 0 {
		return 0, 0, false
	}
	return seq, pid, true
}

func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

func writeHuman(out io.Writer, r *report) {
	var buf strings.Builder
	w := &buf
	short := func(s string) string {
		if len(s) > 12 {
			return s[:12]
		}
		return s
	}
	fmt.Fprintf(w, "oxred %s  (%s..%s, exit %d)\n", r.Verdict, short(r.MergeBase), short(r.Head), r.ExitCode)
	if r.Gates != "on" && r.Gates != "" {
		fmt.Fprintf(w, "  gates %s\n", r.Gates)
	}
	if r.Sandbox != "" && r.Sandbox != "on" {
		fmt.Fprintf(w, "  sandbox %s\n", r.Sandbox)
	}
	if r.Reason != "" {
		fmt.Fprintf(w, "  %s\n", r.Reason)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", r.Error)
	}
	if len(r.ProdFiles) > 0 {
		fmt.Fprintf(w, "  prod: %s\n", strings.Join(r.ProdFiles, ", "))
	}
	// shownErr: message -> where it was first printed ("head", "base
	// file_revert", plus " of <test>" when another test printed it). A repeat
	// names that source: "above" would point at whatever was printed last.
	// Mutation: print "same as above" again and
	// TestWriteHumanLabelsHeadAndBaseErrors fails by assertion.
	type errSrc struct{ label, test string }
	shownErr := map[string]errSrc{}
	shownSame := map[[2]string]bool{}
	curTest := ""
	showErr := func(label, msg string) {
		if msg == "" {
			return
		}
		if src, ok := shownErr[msg]; ok {
			key := [2]string{label, msg}
			if !shownSame[key] {
				shownSame[key] = true
				of := ""
				if src.test != curTest {
					of = " of " + src.test
				}
				fmt.Fprintf(w, "    %s: same as %s%s\n", label, src.label, of)
			}
			return
		}
		shownErr[msg] = errSrc{label, curTest}
		fmt.Fprintf(w, "    %s:\n", label)
		for _, ln := range strings.Split(msg, "\n") {
			fmt.Fprintf(w, "    %s\n", ln)
		}
	}
	for _, t := range r.Tests {
		shownSame = map[[2]string]bool{}
		curTest = t.ID
		ex := ""
		if t.Exempt {
			ex = " [exempt]"
		}
		fmt.Fprintf(w, "  %-16s %s (%s)%s: %s\n", t.Verdict, t.ID, t.Kind, ex, t.Reason)
		for i, h := range t.Head {
			if h.O == oError {
				// two head runs are two diagnostics: a repeat must name the
				// run it repeats, so each gets its own label
				label := "head"
				if len(t.Head) > 1 {
					label = fmt.Sprintf("head run %d", i+1)
				}
				showErr(label, h.Msg)
			}
		}
		for _, b := range t.Base {
			if b.O == oError {
				showErr("base "+b.Variant, b.Msg)
			}
		}
	}
	for _, t := range r.Tried {
		fmt.Fprintf(w, "  tried %s: %s\n", t.Variant, t.Result)
	}
	if r.LineMutants != nil {
		fmt.Fprintf(w, "  line mutants: %d survived, %d killed, %d did not build, %d inconclusive (%d run)\n",
			r.LineMutants.Survived, r.LineMutants.Killed, r.LineMutants.NotBuilt, r.LineMutants.Inconclusive, r.LineMutants.Tried)
	}
	if r.Coverage != nil {
		if r.Coverage.Supported {
			fmt.Fprintf(w, "  coverage: %d of %d changed production lines run by the diff-derived tests\n", r.Coverage.Covered, r.Coverage.Total)
		}
		if r.Coverage.Reason != "" {
			fmt.Fprintf(w, "  coverage: not measured: %s\n", r.Coverage.Reason)
		}
		for _, u := range r.Uncovered {
			fmt.Fprintf(w, "  uncovered %s: lines %s\n", u.File, lineRanges(u.Lines))
		}
	}
	if r.Holdout != nil {
		fmt.Fprintf(w, "  holdout: %s (%d tests)\n", r.Holdout.Status, len(r.Holdout.Tests))
	}
	for _, f := range r.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if f.Test != "" {
			loc += " " + f.Test
		}
		if f.Equivalence != "" {
			loc += fmt.Sprintf(" [%s, %s]", f.Equivalence, f.EquivalenceReason)
		}
		fmt.Fprintf(w, "  finding %s %s: %s\n", f.Detector, loc, f.Text)
	}
	// One line per failed policy rule, naming the files and the exempt marker.
	for _, p := range r.Policy {
		if p.OK {
			continue
		}
		line := fmt.Sprintf("  policy %s (%s) failed: %s", p.ID, p.Kind, p.Message)
		if len(p.Files) > 0 {
			line += "; files: " + strings.Join(p.Files, ", ")
		}
		if p.ExemptHint != "" {
			line += "; exempt: add " + p.ExemptHint + " to the PR title"
		}
		fmt.Fprintln(w, line)
	}
	_, _ = io.WriteString(out, terminalSafe(buf.String()))
}
