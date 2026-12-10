// SPDX-License-Identifier: Apache-2.0

// Command oxred proves that a change's new or changed tests guard its
// production change (FAIL_TO_PASS), keep old tests passing (PASS_TO_PASS),
// and reports diff-level test-cheating patterns beside the verdict.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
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
	failOn, historyFile                string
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
	fs.StringVar(&o.jsonOut, "json", "", "write the JSON summary to this file instead of stdout")
	fs.BoolVar(&o.noP2P, "no-p2p", false, "skip the merge-base PASS_TO_PASS run: turns off the REGRESSION and unidentified-test gates (the report explains which gates are off)")
	fs.BoolVar(&o.noCoverage, "no-coverage", false, "skip the coverage run of the changed lines")
	fs.BoolVar(&o.noLineMutants, "no-line-mutants", false, "skip the line mutant pass of the changed Go production lines")
	fs.Var(&v.lports, "loopback-port", "allow test code to reach this loopback port under the sandbox (repeatable; by default ports with no host listener are open)")
	fs.BoolVar(&o.noSandbox, "no-sandbox", false, "run test code without sandbox-exec (macOS); the JSON records sandbox: off")
	fs.StringVar(&v.historyFile, "history", "", "append a one-line record of this run to this JSONL file (default: $OXRED_HISTORY, else the OS state directory); read it with `oxred stats`")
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
	if o.pr > 0 && o.prTitle != "" {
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
	if !fv.noHistory && o.jsonOut != "" {
		// --json truncates its file: it must never be the history.
		if hp, herr := historyPath(fv.historyFile); herr == nil && samePath(o.jsonOut, hp) {
			fmt.Fprintf(stderr, "oxred: --json and the history file are the same file (%s); give them different paths or use --no-history\n", hp)
			return exitCodes["USAGE"]
		}
	}
	unlock, err := lockHost(stderr)
	if err != nil {
		fmt.Fprintln(stderr, "oxred: lock:", err)
		return exitCodes["ERROR"]
	}
	defer unlock()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := run(ctx, o)
	if err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			rep.Verdict, rep.ExitCode = "USAGE", exitCodes["USAGE"]
		} else {
			rep.Verdict, rep.ExitCode = "ERROR", exitCodes["ERROR"]
		}
		rep.Error = err.Error()
	}
	writeHuman(stderr, rep)
	b, _ := json.MarshalIndent(rep, "", "  ")
	code := rep.ExitCode
	if o.jsonOut != "" {
		if err := os.WriteFile(o.jsonOut, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(stderr, "oxred:", err)
			code = exitCodes["ERROR"]
		}
	} else {
		fmt.Fprintln(stdout, string(b))
	}
	// History goes last: creating its directory must not change whether the
	// summary write above succeeds, and it never changes the exit code.
	if !fv.noHistory && rep.Verdict != "USAGE" {
		recordRun(stderr, fv.historyFile, o, rep)
	}
	return code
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

// queueDir is the FIFO ticket directory beside the lock file.
func queueDir(lock string) string { return lock + ".queue" }

// lockHost admits one run through a FIFO queue to one of lockSlots() slot
// files (lock.0..lock.N-1) beside the lock file. The lock file itself is
// only the mutex over the queue: it is held for the ticket steps, never
// while a run waits for a slot, so a waiter cannot lose the lock to a
// later arrival: the head ticket takes the first free slot. Tickets are
// <seq>-<pid> files whose zero-padded sequence is the arrival order; a
// ticket whose pid is gone (crashed waiter) is reaped, and the kernel
// releases a crashed holder's flock, so neither wedges the queue.
func lockHost(stderr io.Writer) (func(), error) {
	p, err := lockPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		return nil, err
	}
	mu, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	unlockMu := func() { _ = syscall.Flock(int(mu.Fd()), syscall.LOCK_UN) }
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_EX); err != nil {
		mu.Close()
		return nil, err
	}
	ticket, err := takeTicket(qd)
	unlockMu()
	if err != nil {
		mu.Close()
		return nil, err
	}
	deadline := time.Now().Add(lockWait())
	drop := func() { _ = os.Remove(filepath.Join(qd, ticket)); mu.Close() }
	said := false
	for {
		slot, err := tryHeadSlot(p, qd, mu, ticket)
		if err != nil {
			drop()
			return nil, err
		}
		if slot != nil {
			_ = os.Remove(filepath.Join(qd, ticket))
			return func() { _ = syscall.Flock(int(slot.Fd()), syscall.LOCK_UN); slot.Close(); mu.Close() }, nil
		}
		if time.Now().After(deadline) {
			drop()
			return nil, fmt.Errorf("all %d oxred run slots are busy (%s); gave up after %s: wait for a run to finish or raise OXRED_LOCK_WAIT", lockSlots(), p, lockWait())
		}
		if !said {
			fmt.Fprintf(stderr, "oxred: waiting for an oxred run slot (lock %s, up to %s)\n", p, lockWait())
			said = true
		}
		time.Sleep(lockPollInterval)
	}
}

// tryHeadSlot runs one queue step under the mutex: it reaps tickets whose
// pid is gone, and when this ticket is the head of the queue it takes the
// first free slot. (nil, nil) means the run must keep waiting.
func tryHeadSlot(p, qd string, mu *os.File, ticket string) (*os.File, error) {
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Flock(int(mu.Fd()), syscall.LOCK_UN) }()
	reapStaleTickets(qd)
	head, err := queueHead(qd)
	if err != nil || head != ticket {
		return nil, err
	}
	slot, err := takeSlot(p)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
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

// takeTicket creates this run's ticket under the queue mutex; the
// zero-padded sequence number makes the file name the arrival order.
func takeTicket(qd string) (string, error) {
	entries, err := os.ReadDir(qd)
	if err != nil {
		return "", err
	}
	seq := 0
	for _, e := range entries {
		if n, _, ok := parseTicket(e.Name()); ok && n > seq {
			seq = n
		}
	}
	name := fmt.Sprintf("%08d-%d", seq+1, os.Getpid())
	f, err := os.OpenFile(filepath.Join(qd, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	return name, f.Close()
}

// queueHead returns the oldest ticket: the zero-padded sequence numbers
// make file-name order the arrival order.
func queueHead(qd string) (string, error) {
	entries, err := os.ReadDir(qd)
	if err != nil {
		return "", err
	}
	head := ""
	for _, e := range entries {
		if head == "" || e.Name() < head {
			head = e.Name()
		}
	}
	return head, nil
}

// reapStaleTickets removes tickets whose pid is gone: a crashed waiter
// must not wedge the queue behind it. A crashed slot holder needs no
// reaping: the kernel releases its flock when the process dies.
func reapStaleTickets(qd string) {
	entries, err := os.ReadDir(qd)
	if err != nil {
		return
	}
	for _, e := range entries {
		_, pid, ok := parseTicket(e.Name())
		if ok && !pidAlive(pid) {
			_ = os.Remove(filepath.Join(qd, e.Name()))
		}
	}
}

// parseTicket splits a ticket name into its sequence number and pid.
func parseTicket(name string) (seq, pid int, ok bool) {
	i := strings.IndexByte(name, '-')
	if i <= 0 {
		return 0, 0, false
	}
	seq, err1 := strconv.Atoi(name[:i])
	pid, err2 := strconv.Atoi(name[i+1:])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return seq, pid, true
}

// pidAlive reports whether a pid names a live process: signal 0 either
// delivers (alive) or fails with EPERM (alive, not ours).
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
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
