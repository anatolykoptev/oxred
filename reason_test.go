// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// runRec runs the fixture with its own history file and returns the report
// and the one record the run wrote.
func runRec(t *testing.T, f *fixture, extra ...string) (*report, histRecord) {
	t.Helper()
	h := filepath.Join(t.TempDir(), "h.jsonl")
	r := f.run(append([]string{"--history", h}, extra...)...)
	recs, bad, err := readHistory(h)
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("history: %d records, %d bad, err %v", len(recs), bad, err)
	}
	return r, recs[0]
}

const goAbsBuggy = "package fx\n\nfunc Abs(x int) int { return x }\n"

const goTestAbs = "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"

// Every non-RED verdict has a class, and only an ERROR is internal by default.
// Mutation: add a verdict to exitCodes without a class and this fails by
// assertion.
func TestEveryVerdictHasAClass(t *testing.T) {
	for v := range exitCodes {
		rep := &report{Verdict: v}
		c := rep.classFor(v)
		if v == "RED" {
			if c != "" {
				t.Errorf("RED has class %q", c)
			}
			continue
		}
		if _, ok := classKind[c]; !ok {
			t.Errorf("%s: class %q has no kind", v, c)
		}
		if c == classInternal && v != "ERROR" {
			t.Errorf("%s falls back to internal", v)
		}
	}
}

func TestClassifyError(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	live := context.Background()
	child := errors.New("signal: killed") // what a child process returns after its context was cancelled
	for _, c := range []struct {
		name  string
		ctx   context.Context
		err   error
		class string
		brief reasonText
	}{
		{"child error after cancel", canceled, child, classCanceled, ""},
		{"wrapped cancel", live, fmt.Errorf("run: %w", context.Canceled), classCanceled, ""},
		{"deadline", live, context.DeadlineExceeded, classCanceled, ""},
		{"environment", live, fmt.Errorf("x: %w", &envError{msg: "no link", brief: "link missing"}), classEnvSetup, "link missing"},
		{"other", live, errors.New("boom"), classInternal, ""},
	} {
		class, brief := classifyError(c.ctx, c.err)
		if class != c.class || brief != c.brief {
			t.Errorf("%s: %s %q, want %s %q", c.name, class, brief, c.class, c.brief)
		}
	}
}

// A --link source that is not there is the caller's environment: ERROR with
// class env_setup, and the stored message is the fixed brief that names the
// link and nothing from the error text (which holds the source path).
// Mutation: return a plain error at the --link check in run (core.go) and this
// fails by assertion (class internal); drop the classifyError call in main.go
// and the class is empty; drop the brief and the message is generic.
func TestMissingLinkIsEnvSetupWithoutHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestAbs})
	r, rec := runRec(t, f, "--link", "node_modules="+filepath.Join(home, "nowhere", "node_modules"))
	if r.Verdict != "ERROR" || rec.ReasonClass != classEnvSetup {
		t.Fatalf("verdict %s, record %+v", r.Verdict, rec)
	}
	if want := reasonText("--link source missing: node_modules"); rec.Reason != want {
		t.Errorf("reason %q, want %q", rec.Reason, want)
	}
	if !strings.Contains(r.Error, "nowhere") {
		t.Errorf("the report keeps the full error: %q", r.Error)
	}
}

// A commit the remote cannot serve is an environment error too, and the stored
// text is the fixed brief, not git's output.
// Mutation: drop the brief at ensureCommit (core.go) and this fails by
// assertion.
func TestUnreachableCommitBriefIsFixed(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestAbs})
	r, rec := runRec(t, f, "--base", strings.Repeat("ab", 20))
	if r.Verdict != "ERROR" || rec.ReasonClass != classEnvSetup || rec.Reason != "commit not reachable from origin" {
		t.Errorf("verdict %s, record %+v", r.Verdict, rec)
	}
}

// An internal error stores the phase it ended in and none of the error text:
// a policy file that does not parse fails in the policy stage, and the parser
// quotes the offending input.
// Mutation: drop the stage assignments in run (core.go) and the message loses
// the phase; read rep.Error in reasonOf and the sentinel reaches the history.
func TestInternalErrorStoresThePhaseNotTheText(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, ".oxred/policy.toml": "= = SENTINEL_9f3 [[\n"},
		map[string]string{"m.go": absFix, "m_test.go": goTestAbs})
	r, rec := runRec(t, f)
	if r.Verdict != "ERROR" || rec.ReasonClass != classInternal || rec.Reason != "internal error during policy" {
		t.Errorf("verdict %s (%s), record %+v", r.Verdict, r.Error, rec)
	}
}

// Mutation: drop `tg.tr.env = true` (execute.go) and the class is revert_build.
func TestUnlinkedVitestIsEnvSetup(t *testing.T) {
	nodeModules(t)
	noTypescriptFallback(t)
	f := tsFixture(t, filepath.Join(t.TempDir(), "marker"))
	r, rec := runRec(t, f)
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || !strings.Contains(string(rec.Reason), "--link node_modules") {
		t.Fatalf("verdict %s record %+v", r.Verdict, rec)
	}
	// a collection error that names a package the clone lacks takes the same
	// route through the tests, with the hint in the run-level reason
	nm := nodeModules(t)
	f2, _ := wsFixture(t, "", wsTest)
	r2, rec2 := runRec(t, f2, "--link", "node_modules="+nm)
	if r2.Verdict != "INCONCLUSIVE" || rec2.ReasonClass != classEnvSetup || !strings.Contains(r2.Reason, "--link web/node_modules") {
		t.Errorf("verdict %s reason %q record %+v", r2.Verdict, r2.Reason, rec2)
	}
}

// typescript parses but vitest is missing from the link: INCONCLUSIVE naming
// the --link, never an ERROR carrying an absolute path.
// Mutation: restore the plain fmt.Errorf at vitest not found and this fails by
// assertion (ERROR).
func TestVitestMissingFromLinkIsEnvSetup(t *testing.T) {
	nm := nodeModules(t)
	only := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(only, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(nm, "typescript"), filepath.Join(only, "typescript")); err != nil {
		t.Fatal(err)
	}
	f, _ := wsFixture(t, "", strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1))
	r, rec := runRec(t, f, "--link", "node_modules="+only)
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || rec.Reason != briefVitest || !strings.Contains(r.Reason, "lacks vitest") {
		t.Fatalf("verdict %s (%s) record %+v", r.Verdict, r.Error, rec)
	}
}

// Head failures split on how they fail: a test that ran and failed, and a head
// that does not build.
// Mutation: make classFor return head_tests_fail for every HEAD_FAILS and the
// build-error half fails by assertion.
func TestHeadFailsClasses(t *testing.T) {
	failing := "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": goAbsBuggy + "\nfunc Neg(x int) int { return x }\n", "m_test.go": failing})
	r, rec := runRec(t, f)
	if r.Verdict != "HEAD_FAILS" || rec.ReasonClass != classHeadTestsFail || !strings.Contains(string(rec.Reason), "fx::TestAbsNegative") && !strings.Contains(string(rec.Reason), "TestAbsNegative") {
		t.Errorf("failing test: verdict %s record %+v", r.Verdict, rec)
	}
	broken := strings.Replace(failing, "Abs(-2)", "Missing(-2)", 1)
	f = newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": goAbsBuggy + "\nfunc Neg(x int) int { return x }\n", "m_test.go": broken})
	r, rec = runRec(t, f)
	if r.Verdict != "HEAD_FAILS" || rec.ReasonClass != classHeadBuildError {
		t.Errorf("build error: verdict %s record %+v", r.Verdict, rec)
	}
}

// Mutation: drop the NOT_RED mapping in verdictClass and the class is empty.
func TestJudgedVerdictRecordsItsClass(t *testing.T) {
	passing := "package fx\n\nimport \"testing\"\n\nfunc TestAbsPositive(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": passing})
	r, rec := runRec(t, f)
	if r.Verdict != "NOT_RED" || rec.ReasonClass != classJudged || rec.Reason == "" {
		t.Errorf("verdict %s record %+v", r.Verdict, rec)
	}
}

func TestScrubReason(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	long := strings.Repeat("é", reasonMax+50)
	for _, c := range []struct{ name, in, want string }{
		{"home", "open " + home + "/src/x/y.go: no such file", "open ~/src/x/y.go: no such file"},
		{"other home", "see /" + "Users/someone/proj and /" + "home/dev/z", "see ~/proj and ~/z"},
		{"control", "line1\n\tline2\x1b[31m red\x00", "line1 line2[31m red"},
		{"repo path", "no go.mod under /srv/work/repo/pkg", "no go.mod under ./pkg"},
	} {
		repo := ""
		if c.name == "repo path" {
			repo = "/srv/work/repo"
		}
		if got := scrubReason(reasonText(c.in), repo); string(got) != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	got := string(scrubReason(reasonText(long), ""))
	if utf8.RuneCountInString(got) != reasonMax || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Errorf("truncation: %d runes, valid=%v", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
}

// Stats keep the environment apart from the tool's limits, count old rows in
// their own bucket, and ignore RED and state records.
// Mutation: drop the by_reason accumulation in computeStatsOpts and this fails
// by assertion.
func TestStatsByReason(t *testing.T) {
	mk := func(verdict, class string) histRecord {
		r := rec("o/a", 0, verdict+class, verdict, "2026-12-01T10:00:00Z")
		r.ReasonClass = class
		return r
	}
	obs := mk("ERROR", classInternal)
	obs.Source = sourceObserved
	recs := []histRecord{
		mk("RED", ""),
		mk("INCONCLUSIVE", classEnvSetup), mk("INCONCLUSIVE", classEnvSetup), mk("INCONCLUSIVE", classRevertBuild),
		mk("UNSUPPORTED", classToolUnsupported),
		mk("UNSUPPORTED", ""), // v1 row: the verdict fixes the class
		mk("ERROR", ""),       // v1 row: unknown
		mk("ERROR", classCanceled),
		mk("NOT_RED", classJudged),
		obs,
	}
	s := computeStats(recs, time.Time{}, "", "")
	want := map[string]reasonStat{
		classEnvSetup: {"environment", 2}, classRevertBuild: {"tool_limit", 1}, classToolUnsupported: {"tool_limit", 2},
		classUnrecorded: {"unknown", 1}, classCanceled: {"caller", 1}, classJudged: {"change", 1},
	}
	if len(s.ByReason) != len(want) {
		t.Errorf("by_reason = %+v", s.ByReason)
	}
	for c, w := range want {
		if s.ByReason[c] != w {
			t.Errorf("%s = %+v, want %+v", c, s.ByReason[c], w)
		}
	}
	if s.NonVerdicts != 7 {
		t.Errorf("non_verdicts = %d, want 7", s.NonVerdicts)
	}
	var out bytes.Buffer
	writeStats(&out, s)
	txt := out.String()
	if !strings.Contains(txt, "REASON") || strings.Index(txt, classEnvSetup) > strings.Index(txt, classToolUnsupported) {
		t.Errorf("the environment must print before the tool limits:\n%s", txt)
	}
}

// With every test exempted nothing stops the run early, and a diff-side
// unidentified assertion is reported once, not again as a runner-side one.
// Mutation: append an unidentified_test finding next to addUnidentified in
// changedOutsideTests (identify.go) and this fails by assertion (two findings).
func TestDiffSideUnidentifiedIsReportedOnce(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
		map[string]string{
			"m.go":        absFix,
			"old_test.go": strings.Replace(base, "Abs(2) != 2", "Abs(3) != 3", 1),
			"new_test.go": goTestAbs,
		})
	r := f.run("--exempt", "TestAbsNegative", "--no-history")
	n := 0
	for _, fi := range r.Findings {
		if fi.Detector == "unidentified_test" {
			n++
		}
	}
	if n != 1 || r.Verdict != "NO_TESTS" {
		t.Errorf("verdict %s with %d unidentified_test findings, want NO_TESTS with 1: %+v", r.Verdict, n, r.Findings)
	}
}

// An exempt environment gap does not decide the verdict, so it must not decide
// the class either.
// Mutation: drop `&& !t.Exempt` in classFor and this fails by assertion.
func TestExemptEnvGapDoesNotClassTheRun(t *testing.T) {
	rep := &report{Tests: []*testReport{{Verdict: vInconclusive, env: true, Exempt: true}, {Verdict: vInconclusive}}}
	if c := rep.classFor("INCONCLUSIVE"); c != classRevertBuild {
		t.Errorf("class %s, want %s", c, classRevertBuild)
	}
	rep.Tests[1].env = true
	if c := rep.classFor("INCONCLUSIVE"); c != classEnvSetup {
		t.Errorf("class %s, want %s", c, classEnvSetup)
	}
}

// With --js-root the missing vitest is the one under the js root, and the
// hint names that link, not the root's.
// Mutation: ignore opt.jsRoot in vitestMissingFix and this fails by assertion.
func TestVitestMissingHintNamesTheJsRootLink(t *testing.T) {
	rc := &runCtx{opt: &options{jsRoot: "web"}}
	if got := vitestMissingFix(rc); !strings.Contains(got, "--link web/node_modules") {
		t.Errorf("hint %q", got)
	}
	rc.opt.links = []string{"node_modules=/x"}
	if got := vitestMissingFix(rc); strings.Contains(got, "your --link") || !strings.Contains(got, "--link web/node_modules") {
		t.Errorf("a root link is not the js root's: %q", got)
	}
	rc.opt.links = []string{"web/node_modules=/x"}
	if got := vitestMissingFix(rc); !strings.Contains(got, "your --link web/node_modules") {
		t.Errorf("hint %q", got)
	}
}

// reasonOf is built from oxred's own text: neither an error's text nor a
// test's runner output reaches the history, whatever it contains.
// Mutation: read rep.Error (or a head result's Msg) into the message in
// reasonOf and this fails by assertion.
func TestReasonNeverCarriesRawText(t *testing.T) {
	const sentinel = "SENTINEL_9f3"
	errRep := &report{Verdict: "ERROR", ReasonClass: classInternal,
		Error: "git fetch origin x: exit status 128: fatal: " + sentinel}
	if _, msg := reasonOf(errRep); strings.Contains(string(msg), sentinel) || msg == "" {
		t.Errorf("ERROR reason %q", msg)
	}
	headRep := &report{Verdict: "HEAD_FAILS", ReasonClass: classHeadTestsFail, Reason: "1 test(s) fail or flake at head",
		note: "1 test(s) fail or flake at head",
		Tests: []*testReport{{ID: "pkg::TestX", Verdict: vHeadFails, Reason: "fails at head " + sentinel,
			Head: []tres{{O: oError, Msg: "panic: " + sentinel}}}}}
	if _, msg := reasonOf(headRep); strings.Contains(string(msg), sentinel) || !strings.Contains(string(msg), "pkg::TestX") {
		t.Errorf("HEAD_FAILS reason %q", msg)
	}
	// the report's free reason text is not the history's: only note is
	freeRep := &report{Verdict: "INCONCLUSIVE", ReasonClass: classEnvSetup, Reason: "module " + sentinel + " is not importable", note: briefPytestImport}
	if _, msg := reasonOf(freeRep); strings.Contains(string(msg), sentinel) || msg != briefPytestImport {
		t.Errorf("INCONCLUSIVE reason %q", msg)
	}
}

// An environment gap stores a fixed brief and keeps the detailed text in the
// report, for the vitest path (a dependency the caller's checkout resolves) and
// when a --link source lacks vitest. The pytest path is covered at the unit
// level above: it needs an interpreter.
// Mutation: store tg.tr.Reason (not envBrief) in overall(), or drop the detail
// in finishAs, and this fails by assertion.
func TestEnvGapStoresTheBriefAndReportKeepsTheDetail(t *testing.T) {
	nm := nodeModules(t)
	f, _ := wsFixture(t, "", wsTest)
	r, rec := runRec(t, f, "--link", "node_modules="+nm)
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || rec.Reason != briefVitestImport {
		t.Fatalf("verdict %s, record %+v", r.Verdict, rec)
	}
	if !strings.Contains(r.Reason, "fx-dep") || !strings.Contains(r.Reason, "--link web/node_modules") {
		t.Errorf("the report keeps the detail: %q", r.Reason)
	}
}

// The text an ERROR or a HEAD_FAILS stores, per case.
// Mutation: change a case's wording in errorBrief or headOutcomeWord and the
// row fails by assertion.
func TestReasonText(t *testing.T) {
	for _, c := range []struct {
		name string
		rep  *report
		want reasonText
	}{
		{"canceled", &report{Verdict: "ERROR", ReasonClass: classCanceled, stage: stageExecute}, "canceled during execute"},
		{"canceled, no stage", &report{Verdict: "ERROR", ReasonClass: classCanceled}, "canceled"},
		{"environment", &report{Verdict: "ERROR", ReasonClass: classEnvSetup, brief: "gh pr view failed", stage: stageResolve}, "gh pr view failed"},
		{"environment, imported summary", &report{Verdict: "ERROR", ReasonClass: classEnvSetup}, "environment error"},
		{"internal", &report{Verdict: "ERROR", ReasonClass: classInternal, stage: stageMutants}, "internal error during mutants"},
		{"fails", &report{Verdict: "HEAD_FAILS", note: "R", Tests: []*testReport{{ID: "A", Verdict: vHeadFails, Head: []tres{{O: oFail}}}}}, "R; first: A fails"},
		{"flaky", &report{Verdict: "HEAD_FAILS", note: "R", Tests: []*testReport{{ID: "A", Verdict: vFlaky, Head: []tres{{O: oPass}, {O: oFail}}}}}, "R; first: A flaky"},
		{"template only", &report{Verdict: "UNSUPPORTED", note: "the change adds tests oxred cannot address"}, "the change adds tests oxred cannot address"},
	} {
		if _, got := reasonOf(c.rep); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The pytest env gap stores the fixed brief: the module name the runner
// printed and the interpreter path stay in the report.
// Mutation: store tg.tr.Reason (not envBrief) for the pytest branch in
// execute.go and this fails by assertion.
func TestPytestImportGapStoresTheBrief(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "fakepython")
	script := "#!/bin/sh\n" +
		"echo \"ImportError while loading conftest 'conftest.py'.\" >&2\n" +
		"echo \"ModuleNotFoundError: No module named 'SENTINEL_9f3'\" >&2\n" +
		"exit 4\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":            "def f(x):\n    return abs(x)\n",
			"tests/test_lib.py": "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
		})
	r, rec := runRec(t, f, "--python", stub)
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || rec.Reason != briefPytestImport {
		t.Fatalf("verdict %s, record %+v", r.Verdict, rec)
	}
	if !strings.Contains(r.Reason, "SENTINEL_9f3") {
		t.Errorf("the report keeps the module: %q", r.Reason)
	}
}

// A holdout directory that cannot be read fails in its own phase, not the
// policy's.
// Mutation: drop the stageHoldout assignment in run (core.go) and this fails
// by assertion (policy).
func TestHoldoutFailureHasItsOwnPhase(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestAbs})
	r, rec := runRec(t, f, "--holdout", filepath.Join(t.TempDir(), "absent"))
	if r.Verdict != "ERROR" || rec.Reason != "internal error during holdout" {
		t.Errorf("verdict %s (%s), record %+v", r.Verdict, r.Error, rec)
	}
}
