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

// a Go test whose doc comment quotes code (as a `// Mutation:` note does) must
// not read as an assertion outside every test.
const goTestQuotedComment = "package fx\n\nimport \"testing\"\n\n" +
	"// Mutation: in Abs, `if x < 0 {` is removed; t.Fatal fires on the result != 2.\n" +
	"// require.Equal(t, 2, Abs(-2)) is the check.\n" +
	"func TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"

// Mutation: drop the `!skip(l)` guards in changedOutsideTests (identify.go)
// and this fails by assertion (UNSUPPORTED instead of RED).
func TestCommentQuotingCodeIsNotAnUnidentifiedAssertion(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestQuotedComment})
	r, rec := runRec(t, f)
	expect(t, r, "RED", map[string]string{"TestAbsNegative": vRed})
	if hasFinding(r, "unidentified_test", "") {
		t.Errorf("a comment line was reported as an assertion: %+v", r.Findings)
	}
	if rec.V != historyVersion || rec.ReasonClass != "" || rec.Reason != "" {
		t.Errorf("a RED run records no reason: %+v", rec)
	}
}

// The same hole in the other languages' patterns: a line comment that quotes
// an assertion is a comment, a trailing comment after code is not.
func TestCommentPatterns(t *testing.T) {
	for _, c := range []struct {
		lang, line string
		comment    bool
	}{
		{"ts", "  // expect(x).toBe(1)", true}, {"ts", "  expect(x).toBe(1) // ok", false},
		{"py", "    # self.assertEqual(a, b)", true}, {"py", "    assert a == b  # ok", false},
	} {
		if got := patterns[c.lang].comment.MatchString(c.line); got != c.comment {
			t.Errorf("%s %q: comment=%v, want %v", c.lang, c.line, got, c.comment)
		}
	}
}

// Go comment-only lines come from the lexer: block comment interiors count,
// a line with code beside a comment does not.
// Mutation: make goCommentLines return nil and this fails by assertion.
func TestGoCommentLines(t *testing.T) {
	src := "package fx\n\n// if a != b {\nfunc F() {\n\t/* first\n\tif x != y {\n\t*/\n\t/* inline */ if a != b {\n\t}\n\tx := 1 // if c != d {\n}\n"
	p, err := goAdapter{}.parse(context.Background(), nil, "m_test.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	in := func(no int) bool {
		for _, c := range p.CommentLines {
			if no >= c[0] && no <= c[1] {
				return true
			}
		}
		return false
	}
	for no, want := range map[int]bool{3: true, 5: true, 6: true, 7: true, 8: false, 10: false} {
		if in(no) != want {
			t.Errorf("line %d: comment-only=%v, want %v (%v)", no, in(no), want, p.CommentLines)
		}
	}
}

// An assertion changed inside a testify-style suite method is known from the
// diff alone: the run stops before any test runs, names the shape, and says
// UNSUPPORTED even though a new test fails at head (which a full run would
// have reported as HEAD_FAILS).
// Mutation: delete the staticUnidentified branch in run (core.go) and this
// fails by assertion (HEAD_FAILS, tests ran).
func TestStaticUnidentifiedFailsFastNamingTheShape(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	head := strings.Replace(base, "Abs(2) != 2", "Abs(3) != 3", 1)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
		map[string]string{
			"m.go":        goAbsBuggy + "\nfunc Neg(x int) int { return x }\n",
			"old_test.go": head,
			"new_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
		})
	r, rec := runRec(t, f)
	if r.Verdict != "UNSUPPORTED" || !strings.Contains(r.Reason, "suite method") || !strings.Contains(r.Reason, "no test was run") {
		t.Fatalf("verdict %s reason %q, want UNSUPPORTED naming the suite method", r.Verdict, r.Reason)
	}
	if len(r.Runs) != 0 || len(r.Commands) != 0 {
		t.Errorf("tests were run: %+v %v", r.Runs, r.Commands)
	}
	if n := len(r.Findings); n != 1 {
		t.Errorf("%d findings, want exactly one per changed file: %+v", n, r.Findings)
	}
	if rec.ReasonClass != classToolUnsupported || !strings.Contains(rec.Reason, "suite method") {
		t.Errorf("record %+v", rec)
	}
}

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

func TestErrorClass(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	live := context.Background()
	child := errors.New("signal: killed") // what a child process returns after its context was cancelled
	for _, c := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"child error after cancel", canceled, child, classCanceled},
		{"wrapped cancel", live, fmt.Errorf("run: %w", context.Canceled), classCanceled},
		{"deadline", live, context.DeadlineExceeded, classCanceled},
		{"environment", live, fmt.Errorf("x: %w", &envError{"no link"}), classEnvSetup},
		{"other", live, errors.New("boom"), classInternal},
	} {
		if got := errorClass(c.ctx, c.err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// A --link source that is not there is the caller's environment: ERROR with
// class env_setup, and the stored message names no home directory.
// Mutation: return a plain error at the --link check in run (core.go) and this
// fails by assertion (class internal); drop the errorClass call in main.go and
// the class is empty.
func TestMissingLinkIsEnvSetupWithoutHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestQuotedComment})
	r, rec := runRec(t, f, "--link", "node_modules="+filepath.Join(home, "nowhere", "node_modules"))
	if r.Verdict != "ERROR" || rec.ReasonClass != classEnvSetup {
		t.Fatalf("verdict %s, record %+v", r.Verdict, rec)
	}
	if strings.Contains(rec.Reason, home) || !strings.Contains(rec.Reason, "~/nowhere") || !strings.Contains(rec.Reason, "--link") {
		t.Errorf("reason %q: want the --link hint with the home path shortened", rec.Reason)
	}
}

// Mutation: drop `tg.tr.env = true` (execute.go) and the class is revert_build.
func TestUnlinkedVitestIsEnvSetup(t *testing.T) {
	nodeModules(t)
	f := tsFixture(t, filepath.Join(t.TempDir(), "marker"))
	r, rec := runRec(t, f)
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || !strings.Contains(rec.Reason, "--link node_modules") {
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
	if r.Verdict != "INCONCLUSIVE" || rec.ReasonClass != classEnvSetup || !strings.Contains(rec.Reason, "lacks vitest") || strings.Contains(rec.Reason, only) {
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
	if r.Verdict != "HEAD_FAILS" || rec.ReasonClass != classHeadTestsFail || !strings.Contains(rec.Reason, "fx::TestAbsNegative") && !strings.Contains(rec.Reason, "TestAbsNegative") {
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
		{"url userinfo", "fetch https://user:pw@git.example.invalid/o/n failed", "fetch https://<redacted>@git.example.invalid/o/n failed"},
		{"gh token", "bad ghp_0123456789abcdefghijABCDEFGH here", "bad <redacted> here"},
		{"kv", "API_TOKEN=abc123 and password: hunter2 x", "API_TOKEN=<redacted> and password: <redacted> x"},
		{"bearer", "Authorization: Bearer abcdefgh12345678", "Authorization: <redacted> <redacted>"},
		{"json key", `{"db_password": "hunter 2", "n": 1}`, `{"db_password": <redacted>, "n": 1}`},
		{"quoted key", "got 'api_key'='abc def' back", "got 'api_key'=<redacted> back"},
		{"control", "line1\n\tline2\x1b[31m red\x00", "line1 line2[31m red"},
		{"repo path", "no go.mod under /srv/work/repo/pkg", "no go.mod under ./pkg"},
	} {
		repo := ""
		if c.name == "repo path" {
			repo = "/srv/work/repo"
		}
		if got := scrubReason(c.in, repo); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	got := scrubReason(long, "")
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
// Mutation: loop over all of r.unidentified (not from `first`) in
// findUnidentified (execute.go) and this fails by assertion (two findings).
func TestDiffSideUnidentifiedIsReportedOnce(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
		map[string]string{
			"m.go":        absFix,
			"old_test.go": strings.Replace(base, "Abs(2) != 2", "Abs(3) != 3", 1),
			"new_test.go": goTestQuotedComment,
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

// A block comment's interior and an inline comment before code decide on the
// code only: the first is no assertion, the second line is.
// Mutation: replace CommentLines with a line-prefix check and this fails.
func TestBlockCommentInteriorIsNotAnAssertionButInlineCodeIs(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\t/*\n\tnote\n\t*/\n\tx := Abs(2)\n\t_ = x\n}\n"
	headQuoted := strings.Replace(base, "\tnote\n", "\tif x != y {\n", 1)
	headInline := strings.Replace(base, "\t_ = x\n", "\t/* c */ if x != 2 { t.Fatal(\"x\") }\n", 1)
	run := func(head string) *report {
		f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
			map[string]string{"m.go": absFix, "old_test.go": head, "new_test.go": goTestQuotedComment})
		return f.run("--no-history")
	}
	if r := run(headQuoted); r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("block comment interior: verdict %s %+v", r.Verdict, r.Findings)
	}
	if r := run(headInline); r.Verdict != "UNSUPPORTED" {
		t.Errorf("code after an inline comment: verdict %s %+v", r.Verdict, r.Findings)
	}
}
