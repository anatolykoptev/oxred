// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type options struct {
	repo, base, head, holdout string
	pr                        int
	prod, links, exempt       []string
	vitestArgs                []string
	python, goTags, jsRoot    string
	timeout                   time.Duration
	maxMutants                int
	jsonOut                   string
	noP2P, keep, noSandbox    bool
	noCoverage                bool
	noLineMutants             bool
	loopbackPorts             []int
	failOn                    map[string]bool
	// history metadata (see histRecord): argv, author lane, and the recheck link
	args                     []string
	agent, trigger, prevHead string
	// cwd is the working directory of the run (relative flag values resolve
	// against it on replay); recordRepo and recordPR override the identity the
	// record carries when recheck planned the run
	cwd, recordRepo string
	recordPR        int
	// prRepo is the owner/name gh resolved a --pr against (which may be an
	// upstream, not the checkout's origin); the history records the PR under it.
	prRepo string
	// prTitle is the PR's title, resolved with --pr (gh) and empty for
	// --base/--head runs: the policy stage's title rules and exempt markers
	// need it.
	prTitle string
}

type runCtx struct {
	testWrapper    []string
	opt            *options
	repo, wt, out  string
	wtReal         string
	head, base, mb string
	bl             *blobs
	changes        []change
	rust           bool // the Rust adapter is among the selected adapters
	iso            *isolation
	// mutTimeout: the go test -timeout of the line mutant pass's mutant runs,
	// scaled from the measured head run (runLineMutants); 0 = the --timeout
	// default. The process-group kill of those runs gets runGrace on top.
	mutTimeout time.Duration
	// passDeadline: the absolute end of the line mutant pass (start +
	// --timeout) or of the per-test coverage pass (coverPerTest); zero outside
	// them. No test command of the pass outlives it.
	passDeadline time.Time
	// tsFallback is the root of the pinned TypeScript install passed to
	// tsparse.cjs when the clone's own typescript has no JS compiler API;
	// empty means none. It is provisioned on first need, never at setup.
	tsFallback string
	// tsFallbackTried: the provider was consulted once. A failed install is
	// not retried for every spec of the same run.
	tsFallbackTried bool
}

func (rc *runCtx) jsRoot() string { return filepath.Join(rc.wt, rc.opt.jsRoot) }

// python picks the interpreter for pytest: --python, then the clone's
// .venv, then the repository's own .venv (uv/venv projects keep it in the
// main checkout, where the throwaway clone never has one), then python3.
// Mutation: drop the rc.repo root from the search and
// TestPythonInterpreterOrder fails by assertion.
func (rc *runCtx) python() string {
	if rc.opt.python != "" {
		return rc.opt.python
	}
	for _, root := range []string{rc.wt, rc.repo} {
		if p := filepath.Join(root, ".venv", "bin", "python"); fileExists(p) {
			return p
		}
	}
	return "python3"
}

// runGrace is the headroom between a go test -timeout and the process-group
// kill of the same command: go's own timeout fires first, so a hung run ends
// on its panic text (which the adapter turns into a kill for mutants) instead
// of on the kill.
const runGrace = 20 * time.Second

// goTimeoutMin is the smallest --timeout-derived go test -timeout.
const goTimeoutMin = 10 * time.Second

func (rc *runCtx) goTimeout() time.Duration {
	if rc.mutTimeout > 0 {
		return rc.mutTimeout
	}
	t := rc.opt.timeout - runGrace
	if t < goTimeoutMin {
		t = rc.opt.timeout
	}
	return t
}

// procTimeout is the termination deadline (SIGTERM to the process group,
// SIGKILL up to killGrace later) of one test command: --timeout, or for a
// line mutant run its own go test -timeout plus runGrace. The line mutant
// pass runs only when that fits in --timeout (lineMutants).
//
// Inside the line mutant pass the deadline is also clamped to the pass's
// absolute end (passDeadline), never below one millisecond: a command
// started near the end is ended by the same SIGTERM/SIGKILL path at it.
func (rc *runCtx) procTimeout() time.Duration {
	d := rc.opt.timeout
	if rc.mutTimeout > 0 {
		d = rc.mutTimeout + runGrace
	}
	if !rc.passDeadline.IsZero() {
		d = max(time.Millisecond, min(d, time.Until(rc.passDeadline)))
	}
	return d
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

var allAdapters = []adapter{goAdapter{}, vitestAdapter{}, pytestAdapter{}, rustAdapter{}}

func adapterByName(n string) adapter {
	for _, a := range allAdapters {
		if a.name() == n {
			return a
		}
	}
	return nil
}

// ---- report shapes ------------------------------------------------------------

type variantOutcome struct {
	Variant string `json:"variant"`
	tres
}

type testReport struct {
	ID              string           `json:"id"`
	Adapter         string           `json:"adapter"`
	Unit            string           `json:"unit"`
	Name            string           `json:"name"`
	Kind            string           `json:"kind"` // new | changed | helper-changed
	RenamedFrom     string           `json:"renamed_from,omitempty"`
	Verdict         string           `json:"verdict"`
	Reason          string           `json:"reason,omitempty"`
	Variant         string           `json:"decided_by,omitempty"`
	Head            []tres           `json:"head,omitempty"`
	Base            []variantOutcome `json:"base,omitempty"`
	ReadsProdSource bool             `json:"reads_prod_source,omitempty"`
	Exempt          bool             `json:"exempt,omitempty"`
	// Executed: the changed lines this test alone executes (coverPerTest).
	// Absent when not measured, empty when measured without a hit.
	Executed []uncoveredFile `json:"executed,omitzero"`
	// env: an INCONCLUSIVE verdict that is an environment gap (a missing link
	// or module), not a revert that does not build. Typed evidence for the
	// run's reason class; never serialised.
	env bool
	// envBrief is the history's fixed text for an env gap (reasonText).
	envBrief       reasonText
	revertBuildGap bool // only a failed revert build permits line evidence
	body, baseBody string
	file           string
}

type finding struct {
	Detector string `json:"detector"`
	File     string `json:"file"`
	Line     int    `json:"line,omitempty"`
	Test     string `json:"test,omitempty"`
	Text     string `json:"text"`
	Note     string `json:"note,omitempty"`
	// Review: a line-level detector that cannot judge assertion strength;
	// it asks a human to review the delta and never changes the verdict.
	Review bool `json:"review_only,omitempty"`
	// Equivalence annotates a surviving Go mutant. A candidate still needs
	// review. These optional annotations never alter the raw counts or gates.
	Equivalence       string `json:"equivalence,omitempty"`
	EquivalenceReason string `json:"equivalence_reason,omitempty"`
	// Gates: the detector is in --fail-on and turned a RED into FLAGGED.
	Gates bool `json:"gates,omitempty"`
}

type tried struct {
	Variant string   `json:"variant"`
	Files   []string `json:"files,omitempty"`
	Applied []string `json:"applied,omitempty"`
	Result  string   `json:"result"`
}

type mutantReport struct {
	ID   string `json:"id"`
	File string `json:"file"`
	// Tree names the tree the mutant was applied to when the same mutant ran
	// on more than one ("fine_revert", "head"); empty otherwise.
	Tree     string   `json:"tree,omitempty"`
	Compiled bool     `json:"compiled"`
	Killed   []string `json:"killed_by,omitempty"`
	Survived []string `json:"survived,omitempty"`
}

// lineMutantReport counts the line mutation pass: Generated is
// before the cap, Tried the mutants actually run (killed +
// killed_by_existing + survived + not_built + inconclusive). Separate from
// the single-unit `mutants` array; omitted when the pass did not run.
type lineMutantReport struct {
	Generated int `json:"generated"`
	Tried     int `json:"tried"`
	Killed    int `json:"killed"`
	// KilledByExisting: survivors of the diff-derived tests that a
	// pre-existing test of the package killed in the whole-package recheck.
	KilledByExisting int `json:"killed_by_existing"`
	Survived         int `json:"survived"`
	NotBuilt         int `json:"not_built"`
	// Inconclusive: mutant runs that hit oxred's termination deadline, or
	// whose targets could not run for a reason other than a compile error.
	Inconclusive int `json:"inconclusive"`
}

// coverageReport is the review-only coverage step: Supported when at least
// one adapter was measured, Covered of Total changed production lines the
// diff-derived tests execute, Reason naming what was not measured.
type coverageReport struct {
	Supported bool   `json:"supported"`
	Covered   int    `json:"covered"`
	Total     int    `json:"total"`
	Reason    string `json:"reason,omitempty"`
	// PerTest: present only when OXRED_TEST_COVERAGE=1 asked for it.
	PerTest *perTestReport `json:"per_test,omitempty"`
}

// perTestReport counts the per-test coverage pass: Eligible passing Go tests,
// Measured the ones with a valid profile of their own, zero hits included.
type perTestReport struct {
	Eligible int `json:"eligible"`
	Measured int `json:"measured"`
}

// uncoveredFile is one file with some of its changed lines, ascending: the
// uncovered ones, or those one test executed (testReport.Executed).
type uncoveredFile struct {
	File  string `json:"file"`
	Lines []int  `json:"lines"`
}

type report struct {
	Tool      string `json:"tool"`
	Repo      string `json:"repo"`
	BaseRef   string `json:"base_ref"`
	Head      string `json:"head"`
	MergeBase string `json:"merge_base"`
	Verdict   string `json:"verdict"`
	ExitCode  int    `json:"exit_code"`
	Reason    string `json:"reason,omitempty"`
	// ReasonClass says what the verdict rests on (reason.go): the caller's
	// environment, a limit of oxred, a defect of oxred, or the change itself.
	// Absent on a RED run and in summaries written before it existed.
	ReasonClass string            `json:"reason_class,omitempty"`
	Adapters    []string          `json:"adapters"`
	ProdFiles   []string          `json:"prod_files"`
	TestFiles   []string          `json:"test_files"`
	KeptFiles   []string          `json:"kept_files_not_reverted"`
	NarrowedBy  []string          `json:"prod_narrowed_by,omitempty"`
	Tests       []*testReport     `json:"tests"`
	NotGuarding []string          `json:"not_guarding"`
	Deleted     []string          `json:"deleted_tests,omitempty"`
	Moved       []string          `json:"moved_tests,omitempty"`
	Tried       []tried           `json:"tried"`
	Mutants     []mutantReport    `json:"mutants,omitempty"`
	LineMutants *lineMutantReport `json:"line_mutants,omitempty"`
	Coverage    *coverageReport   `json:"coverage,omitempty"`
	Uncovered   []uncoveredFile   `json:"uncovered,omitempty"`
	// Policy is the .oxred/policy.toml stage's per-rule results; PolicyOK the
	// stage's overall outcome. Both are omitted when the base commit carries
	// no policy file (the stage is skipped).
	Policy    []policyResult `json:"policy,omitempty"`
	PolicyOK  *bool          `json:"policy_ok,omitempty"`
	Findings  []finding      `json:"findings"`
	Holdout   *holdoutReport `json:"holdout,omitempty"`
	Exempt    []string       `json:"exempt,omitempty"`
	Commands  []string       `json:"commands"`
	Runs      []runSummary   `json:"runs"`
	DurationS float64        `json:"duration_s"`
	Error     string         `json:"error,omitempty"`
	Sandbox   string         `json:"sandbox"`
	Gates     string         `json:"gates"` // "on", or "off: ..." under --no-p2p
	Setup     []string       `json:"setup,omitempty"`
	RunDir    string         `json:"run_dir,omitempty"`

	// stage is the phase run() was in when it last advanced; brief is the
	// fixed one-line text of an environment error. Both feed the history's
	// reason (reasonOf); neither is reported: they are oxred's own words.
	stage reasonText
	brief reasonText
	// note is the history's text for the verdict: Reason's fixed-text twin
	// (reasonText, reason.go). Reason is free text of the report; note never
	// is.
	note reasonText
}

type runSummary struct {
	Variant  string            `json:"variant"`
	Counts   map[outcome]int   `json:"counts"`
	UnitErrs map[string]string `json:"unit_errors,omitempty"`
}

type holdoutReport struct {
	Dir    string            `json:"dir"`
	Status string            `json:"status"` // pass | fail
	Tests  map[string][]tres `json:"tests"`
}

// ---- the run ------------------------------------------------------------------

type target struct {
	ad   adapter
	key  string
	unit string
	name string
	tr   *testReport
}

type runner struct {
	rc      *runCtx
	rep     *report
	changes []change
	status  map[string]byte
	prod    []string
	ads     []adapter
	targets []*target
	holdout map[string][]byte // path -> content
	hoKeys  map[adapter][]string
	shape   shapeOracle       // what the change introduced, for API-shape failures
	baseCfg map[string][]byte // runner config at the merge-base, for revert variants
	// headRun: the measured wall time of the head runs, the scale of the line
	// mutant pass's full-package timeout and budget check (docs/limits.md).
	headRun time.Duration
	// The second head run sizes filtered mutant runs and confirmations.
	selectedRun time.Duration
	// buildCtxCache: module root -> the build context `go list` reports for
	// this run (see buildContext); a nil context means the query failed and
	// the tag filter is skipped for that module.
	buildCtxCache map[string]*build.Context
	// unsupportedTests: changed test files in languages without an adapter.
	unsupportedTests []string
	// unident: every test or assertion oxred cannot address, from the diff, the
	// runner or a template name: the one record the unidentified_test findings
	// and the UNSUPPORTED verdict are both read from (see unidentifiedTest).
	unident []unidentifiedTest
}

// hasNonExempt: some diff-derived test is not exempted (an all-exempt run is
// NO_TESTS, whatever else it finds).
func (r *runner) hasNonExempt() bool {
	for _, tg := range r.targets {
		if !tg.tr.Exempt {
			return true
		}
	}
	return false
}

func (r *runner) cmd(s string) {
	if s != "" {
		r.rep.Commands = append(r.rep.Commands, s)
	}
}

func resolveRefs(ctx context.Context, o *options) (base, head string, err error) {
	if o.pr > 0 {
		cmd := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(o.pr), "--json", "baseRefName,baseRefOid,headRefOid,url,title")
		cmd.Dir = o.repo
		cmd.Env = cleanEnv()
		b, e := cmd.Output()
		if e != nil {
			return "", "", &envError{msg: fmt.Sprintf("gh pr view %d: %v (install and authenticate gh, check the PR number, or pass --base and --head)", o.pr, e), brief: "gh pr view failed"}
		}
		var v struct{ BaseRefName, BaseRefOid, HeadRefOid, URL, Title string }
		if e := json.Unmarshal(b, &v); e != nil {
			return "", "", e
		}
		o.prRepo = prRepoFromURL(v.URL)
		o.prTitle = v.Title
		tip, e := baseTip(ctx, o, v.BaseRefName, v.BaseRefOid)
		if e != nil {
			return "", "", e
		}
		return tip, v.HeadRefOid, nil
	}
	return o.base, o.head, nil
}

// baseTip is the commit a --pr run takes as its base: the current tip of the
// PR's base branch. gh's baseRefOid is the base commit GitHub last recorded for
// the PR and lags a base branch that has moved since; the policy stage reads
// .oxred/policy.toml at the base, so a stale base applies a stale policy. The
// tip is read from the repository gh resolved the PR against (o.prRepo).
func baseTip(ctx context.Context, o *options, branch, recordedOid string) (string, error) {
	if o.prRepo == "" || branch == "" {
		return "", &envError{msg: fmt.Sprintf("gh pr view %d named no base branch or repository to read the base tip from (pass --base and --head)", o.pr), brief: "gh pr view incomplete"}
	}
	// Each segment is escaped: a branch name may hold '#' or '?', which gh api
	// would otherwise send as a URL fragment or query.
	segs := strings.Split(branch, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	cmd := exec.CommandContext(ctx, "gh", "api", "repos/"+o.prRepo+"/git/ref/heads/"+strings.Join(segs, "/"))
	cmd.Dir = o.repo
	cmd.Env = cleanEnv()
	b, err := cmd.Output()
	if err != nil {
		return "", &envError{msg: fmt.Sprintf("gh api: cannot read the tip of %s in %s: %v (the PR's recorded base %s may be stale; pass --base and --head to choose one)", branch, o.prRepo, err, recordedOid), brief: "gh api base tip failed"}
	}
	var v struct {
		Ref    string
		Object struct{ SHA string }
	}
	// The answer must be for this very branch, never a prefix match or a sibling.
	if err := json.Unmarshal(b, &v); err != nil || v.Object.SHA == "" || v.Ref != "refs/heads/"+branch {
		return "", &envError{msg: fmt.Sprintf("gh api: no commit in the answer for the base branch tip of %s in %s", branch, o.prRepo), brief: "gh api base tip unreadable"}
	}
	return v.Object.SHA, nil
}

// prRepoFromURL is the owner/name of a pull request URL
// (https://host/owner/name/pull/N), "" when the URL has another shape.
func prRepoFromURL(u string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	if len(parts) < 5 || parts[3] != "pull" || parts[1] == "" || parts[2] == "" {
		return ""
	}
	return canonRepo(parts[1]+"/"+parts[2], "")
}

func ensureCommit(ctx context.Context, repo, ref string) (string, error) {
	if sha, err := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
		return sha, nil
	}
	if _, err := gitCmd(ctx, repo, "fetch", "--quiet", "origin", ref); err != nil {
		return "", &envError{msg: fmt.Sprintf("commit %s not in %s and fetching it from origin failed: %v (pass a commit the remote can serve)", ref, repo, err), brief: "commit not reachable from origin"}
	}
	return gitOut(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
}

// noP2PGates: --no-p2p skips the merge-base run, which the REGRESSION gate and
// the runner-side unidentified-test check compare against.
const noP2PGates = "off: --no-p2p skips the merge-base run, so neither REGRESSION nor the runner-side unidentified-test check is made (a changed assertion no test owns still ends the run as UNSUPPORTED)"

func run(ctx context.Context, o *options) (*report, error) {
	start := time.Now()
	rep := &report{Tool: "oxred", Repo: o.repo, Findings: []finding{}, NotGuarding: []string{}, Tests: []*testReport{}, Tried: []tried{}, Commands: []string{}, Runs: []runSummary{}, Gates: "on"}
	if o.noP2P {
		rep.Gates = noP2PGates
	}
	defer func() { rep.DurationS = time.Since(start).Round(time.Second).Seconds() }()
	// Keep progress and the report's reason-stage on the same transitions.
	scope := scopeOf(ctx)
	parent := ctx
	advance := func(stage reasonText) {
		if rep.stage != "" {
			scope.emit("stage", "end", nil)
		}
		rep.stage = stage
		if scope.p != nil {
			scope.stage = stageClass(stage)
			ctx = context.WithValue(parent, progressKey{}, scope)
			scope.emit("stage", "begin", nil)
		}
	}
	defer func() { scope.emit("stage", "end", nil) }()
	advance(stageResolve)
	baseRef, headRef, err := resolveRefs(ctx, o)
	if err != nil {
		return rep, err
	}
	rep.BaseRef = baseRef
	head, err := ensureCommit(ctx, o.repo, headRef)
	if err != nil {
		return rep, err
	}
	base, err := ensureCommit(ctx, o.repo, baseRef)
	if err != nil {
		return rep, err
	}
	mb, err := gitOut(ctx, o.repo, "merge-base", base, head)
	if err != nil {
		return rep, err
	}
	rep.Head, rep.MergeBase, rep.BaseRef = head, mb, base
	advance(stageDiff)
	bl := &blobs{repo: o.repo, m: map[string][]byte{}, ok: map[string]bool{}}
	r := &runner{rc: &runCtx{opt: o, repo: o.repo, head: head, base: base, mb: mb, bl: bl}, rep: rep, status: map[string]byte{}}
	if r.changes, err = changedFiles(ctx, o.repo, mb, head); err != nil {
		return rep, err
	}
	r.rc.changes = r.changes
	if err := r.classifyFiles(ctx); err != nil {
		return rep, err
	}
	advance(stagePolicy)
	// The policy stage reads .oxred/policy.toml at the base commit and checks
	// the change against it. It needs no tree, so it runs before the clone;
	// a config that does not parse fails the run here, before any test runs.
	if err := r.policyStage(ctx); err != nil {
		return rep, err
	}
	advance(stageHoldout)
	if err := r.loadHoldout(); err != nil {
		return rep, err
	}
	// Static detectors need no tree.
	r.detectStatic(ctx)
	if len(r.ads) == 0 {
		unsupported := false
		for _, c := range r.changes {
			if testAdapterFor(c.Path) == "unsupported" {
				unsupported = true
			}
		}
		if unsupported {
			if len(r.prod) == 0 {
				return r.finish("NO_PROD_CHANGE", noProdReason), nil
			}
			return r.finish("UNSUPPORTED", "the changed tests are in a language oxred has no adapter for (Swift, Kotlin, ...)"), nil
		}
		return r.finish("NO_TESTS", "the diff changes no test file of a supported runner"), nil
	}
	advance(stageClone)
	run, err := newRunDir()
	if err != nil {
		return rep, err
	}
	if o.keep {
		rep.RunDir = run
	} else {
		defer func() {
			if err := removeRunDir(run); err != nil {
				fmt.Fprintln(os.Stderr, "oxred: cleanup:", err)
			}
		}()
	}
	r.rc.out = filepath.Join(run, "out")
	t, err := newTree(ctx, o.repo, filepath.Join(run, "wt"), r.rc.out, head, bl)
	if err != nil {
		return rep, err
	}
	r.rc.wt = t.dir
	r.rc.wtReal = t.dir
	if real, err := filepath.EvalSymlinks(t.dir); err == nil {
		r.rc.wtReal = real
	}
	advance(stageLink)
	for _, l := range o.links {
		name, src, _ := strings.Cut(l, "=")
		if src == "" {
			src = filepath.Join(o.repo, name)
		}
		if !fileExists(src) {
			return rep, &envError{msg: fmt.Sprintf("--link %s: source %s does not exist; create it or pass --link NAME=SRC", name, src), brief: reasonf("--link source missing: %s", name)}
		}
		if err := t.link(ctx, name, src); err != nil {
			return rep, err
		}
		if fileExists(filepath.Join(src, "pyvenv.cfg")) {
			if n, err := rehomeVenv(filepath.Join(t.dir, name), o.repo, t.dir); err != nil {
				return rep, err
			} else if n > 0 {
				rep.Setup = append(rep.Setup, fmt.Sprintf("--link %s: %d editable-install path file(s) repointed at the clone", name, n))
			}
		}
	}
	advance(stageSetup)
	r.rc.rust = containsAdapter(r.ads, "rust")
	if err := r.rc.prepareWrapper(ctx); err != nil {
		return rep, err
	}
	if len(r.rc.testWrapper) > 0 {
		rep.Setup = append(rep.Setup, "using test_wrapper from base commit")
	}
	if r.rc.iso, err = newIsolation(ctx, r.rc, run, o.noSandbox); err != nil {
		return rep, err
	}
	rep.Sandbox = r.rc.iso.status
	rep.Setup = append(rep.Setup, r.rc.iso.notes...)
	if r.rc.iso.profile == "" {
		fmt.Fprintln(os.Stderr, "oxred: WARNING: sandbox "+r.rc.iso.status+": test code runs with your user's file and network access")
	}
	if containsAdapter(r.ads, "go") {
		baseMods := map[string][]byte{}
		for _, c := range r.changes {
			if b := filepath.Base(c.Path); (b == "go.mod" || b == "go.sum") && c.Status == 'M' {
				if src, ok := bl.get(ctx, mb, c.Path); ok {
					baseMods[c.Path] = src
				}
			}
		}
		rep.Setup = append(rep.Setup, goModDownload(ctx, r.rc.iso, t.dir, baseMods)...)
	}
	if r.rc.rust {
		rep.Setup = append(rep.Setup, cargoFetch(ctx, r.rc.iso, t.dir)...)
	}
	advance(stageIdentify)
	if err := r.identify(ctx); err != nil {
		var gap *envGapError
		if errors.As(err, &gap) {
			return r.finishAs(classEnvSetup, "INCONCLUSIVE", gap.brief, gap.reason), nil
		}
		return rep, err
	}
	if len(r.targets) == 0 {
		return r.finish("NO_TESTS", "the changed test files add or change no test function"), nil
	}
	// A changed assertion no named test owns is known from the diff alone, so
	// say so before any test runs: the run could only end UNSUPPORTED later (or
	// HEAD_FAILS, which hides the reason the change cannot be vouched for).
	// It needs no merge-base run, so --no-p2p does not change it.
	if static := r.unidentFrom(originDiff); len(static) > 0 && r.hasNonExempt() {
		var why []string
		for _, u := range static {
			why = append(why, u.String())
		}
		more := ""
		if len(why) > 3 {
			more = fmt.Sprintf(" (+%d more)", len(why)-3)
			why = why[:3]
		}
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "unidentified_tests", Result: "no test was run: the diff changes assertions oxred cannot attribute to a named test"})
		return r.finishAs(classToolUnsupported, "UNSUPPORTED", reasonf("the change adds tests oxred cannot address (%d unidentified): %s%s; no test was run", len(static), strings.Join(why, "; "), more), ""), nil
	}
	advance(stageExecute)
	if err := r.execute(ctx, t); err != nil {
		var gap *envGapError
		if errors.As(err, &gap) {
			return r.finishAs(classEnvSetup, "INCONCLUSIVE", gap.brief, gap.reason), nil
		}
		return rep, err
	}
	// findings must exist before overall(): a --fail-on uncovered_change gates
	// the verdict like every other detector
	advance(stageCoverage)
	if err := r.coverage(ctx, t); err != nil {
		return rep, err
	}
	// A confirmed line mutant kill can resolve a revert-build gap before
	// overall() aggregates the test verdicts and applies --fail-on.
	advance(stageMutants)
	if err := r.lineMutants(ctx, t); err != nil {
		return rep, err
	}
	verdict, note := r.overall()
	return r.finishAs("", verdict, note, r.envDetail(verdict)), nil
}

// policyReplaces reports whether a failed policy rule turns this verdict into
// POLICY_FAIL: the ones that do not flag a problem with the change (a pass, or
// nothing oxred could judge: RED, NO_PROD_CHANGE, UNSUPPORTED, INCONCLUSIVE),
// the unjudged class of the verdict classification in stats.go. Every other verdict is
// already nonzero and flagging, so it is kept (POLICY_FAIL would hide it) and
// policy_ok: false plus the policy section carry the failure; the tool
// outcomes stay too.
func policyReplaces(verdict string) bool {
	_, known := exitCodes[verdict]
	return known && unjudged[verdict]
}

// policyVerdict applies the policy stage to the decided verdict. finish calls
// it, so every way a run ends (the early returns included) honours the stage.
func (r *runner) policyVerdict(verdict string, reason reasonText) (string, reasonText) {
	ids := r.rep.policyFailed()
	if !policyReplaces(verdict) || len(ids) == 0 {
		return verdict, reason
	}
	return "POLICY_FAIL", reasonf("%d of %d rule(s) in %s failed: %s", len(ids), len(r.rep.Policy), policyConfigPath, strings.Join(ids, ", "))
}

func (r *runner) classifyFiles(ctx context.Context) error {
	narrow := r.rc.opt.prod
	used := map[string]bool{}
	adSet := map[string]bool{}
	for _, c := range r.changes {
		r.status[c.Path] = c.Status
		switch classify(c.Path) {
		case roleTest:
			r.rep.TestFiles = append(r.rep.TestFiles, c.Path)
			if a := testAdapterFor(c.Path); a != "" && a != "unsupported" && c.Status != 'D' {
				adSet[a] = true
			} else if a == "unsupported" && c.Status != 'D' {
				r.unsupportedTests = append(r.unsupportedTests, c.Path)
			}
		case roleKept:
			r.rep.KeptFiles = append(r.rep.KeptFiles, c.Path)
		default:
			if strings.HasSuffix(c.Path, ".rs") && c.Status != 'D' {
				for _, sha := range []string{r.rc.head, r.rc.mb} {
					if src, ok := r.rc.bl.get(ctx, sha, c.Path); ok && len(rustScan(src).tests) > 0 {
						adSet["rust"] = true
						break
					}
				}
			}
			if len(narrow) > 0 {
				ok := false
				for _, n := range narrow {
					if c.Path == n || strings.HasPrefix(c.Path, strings.TrimSuffix(n, "/")+"/") {
						ok, used[n] = true, true
					}
				}
				if !ok {
					r.rep.KeptFiles = append(r.rep.KeptFiles, c.Path)
					continue
				}
			}
			r.prod = append(r.prod, c.Path)
		}
	}
	for _, n := range narrow {
		if !used[n] {
			return usageError{fmt.Sprintf("--prod %s matches no changed production file; use a path exactly as it appears in the diff, or omit --prod", n)}
		}
	}
	r.rep.NarrowedBy = narrow
	r.rep.ProdFiles = append([]string{}, r.prod...)
	for _, a := range allAdapters {
		if adSet[a.name()] {
			r.ads = append(r.ads, a)
			r.rep.Adapters = append(r.rep.Adapters, a.name())
		}
	}
	return nil
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func (r *runner) loadHoldout() error {
	dir := r.rc.opt.holdout
	if dir == "" {
		return nil
	}
	r.holdout = map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		r.holdout[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		return err
	}
	if len(r.holdout) == 0 {
		return usageError{"--holdout " + dir + " holds no files; point it at a directory laid out like the repository"}
	}
	for p := range r.holdout {
		if a := adapterByName(testAdapterFor(p)); a != nil {
			found := false
			for _, x := range r.ads {
				found = found || x.name() == a.name()
			}
			if !found {
				r.ads = append(r.ads, a)
				r.rep.Adapters = append(r.rep.Adapters, a.name())
			}
		}
	}
	return nil
}

func (r *runner) finish(verdict string, note reasonText) *report {
	return r.finishAs("", verdict, note, "")
}

// finishAs ends the run with an explicit reason class; "" derives it from the
// final verdict and the tests (classFor). note is the history's text; detail,
// when given, is the report's longer reason in its place (an environment gap
// names the package and the --link to pass).
func (r *runner) finishAs(class, verdict string, note reasonText, detail string) *report {
	verdict, note = r.policyVerdict(verdict, note)
	r.rep.Verdict, r.rep.Reason, r.rep.note = verdict, string(note), note
	if detail != "" && verdict == "INCONCLUSIVE" {
		r.rep.Reason = detail
	}
	if class == "" || verdictClass(verdict) != "" {
		class = r.rep.classFor(verdict)
	}
	r.rep.ReasonClass = class
	r.rep.ExitCode = exitCodes[verdict]
	r.deriveUnidentified()
	sort.Slice(r.rep.Findings, func(i, j int) bool {
		a, b := r.rep.Findings[i], r.rep.Findings[j]
		if a.Detector != b.Detector {
			return a.Detector < b.Detector
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
	return r.rep
}

var exitCodes = map[string]int{
	"RED": 0, "NOT_RED": 10, "PARTIAL": 11, "BUILD_ONLY": 12, "HEAD_FAILS": 13,
	"NO_TESTS": 14, "UNSUPPORTED": 15, "HOLDOUT_FAILS": 16, "REGRESSION": 17, "FLAGGED": 18,
	"INCONCLUSIVE": 19, "NO_PROD_CHANGE": 20, "GH_UNAVAILABLE": 21, "POLICY_FAIL": 22, "USAGE": 2, "ERROR": 3,
}
