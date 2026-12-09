// SPDX-License-Identifier: Apache-2.0

package main

// Line mutants: pure generation/apply/sampling tests plus end-to-end fixtures
// through newFixture (no pytest or Vitest runner needed). The expected
// mutant lists are the reference tool's (go-mutants, commit e7e4105e82f9,
// the four ported families) measured on the same sources.

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
	"time"
)

// lineMutSrc with 1-based line numbers:
//
//	1  package fx
//	2
//	3  func F(a, b int) (int, error) {
//	4  	n := a
//	5  	if a < b && n > 0 {
//	6  		println(a)
//	7  		n += b
//	8  	}
//	9  	for n > 0 {
//	10 		n--
//	11 	}
//	12 	return n, nil
//	13 }
const lineMutSrc = "package fx\n\nfunc F(a, b int) (int, error) {\n\tn := a\n\tif a < b && n > 0 {\n\t\tprintln(a)\n\t\tn += b\n\t}\n\tfor n > 0 {\n\t\tn--\n\t}\n\treturn n, nil\n}\n"

func allLinesChanged(n int) map[int]bool {
	m := map[int]bool{}
	for i := 1; i <= n; i++ {
		m[i] = true
	}
	return m
}

// Mutation: drop any operator case from lineMutGen.visit and this fails by
// assertion (the mutants of the dropped family disappear).
func TestLineMutantsGenerate(t *testing.T) {
	ms, err := goLineMutants("m.go", []byte(lineMutSrc), allLinesChanged(13))
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		line         int
		op, from, to string
	}
	// The reference lists exactly these 8, in this order; nothing for line 4
	// (n := a is a definition), nothing for line 7 (n += b is not a plain
	// assignment) and nothing for the nil on line 12 (an error result, and
	// nil already is the zero).
	wants := []want{
		{5, "condition-negation/negate-condition", "a < b && n > 0", "!(a < b && n > 0)"},
		{5, "comparison/lt-to-le", "<", "<="},
		{5, "comparison/gt-to-ge", ">", ">="},
		{6, "statement-deletion/delete-call-statement", "println(a)", ""},
		{9, "condition-negation/negate-loop-condition", "n > 0", "!(n > 0)"},
		{9, "comparison/gt-to-ge", ">", ">="},
		{10, "statement-deletion/delete-incdec", "n--", ""},
		{12, "return-replacement/return-zero-numeric", "n", "0"},
	}
	if len(ms) != len(wants) {
		for _, m := range ms {
			t.Logf("mutant: %s:%d %s %q -> %q", m.File, m.Line, m.Op, m.From, m.To)
		}
		t.Fatalf("%d mutants, want %d", len(ms), len(wants))
	}
	for i, w := range wants {
		m := ms[i]
		if m.Line != w.line || m.Op != w.op || m.From != w.from || m.To != w.to {
			t.Errorf("mutant %d: line %d op %s %q -> %q, want line %d op %s %q -> %q",
				i, m.Line, m.Op, m.From, m.To, w.line, w.op, w.from, w.to)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), "m.go", m.Content, 0); err != nil {
			t.Errorf("mutant %d does not parse: %v", i, err)
		}
	}
	// only line 12 changed: just the return-zero-numeric
	only := map[int]bool{12: true}
	ms, err = goLineMutants("m.go", []byte(lineMutSrc), only)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Line != 12 || ms[0].Op != "return-replacement/return-zero-numeric" {
		t.Errorf("changed {12}: got %d mutants %+v, want just the return-zero-numeric at line 12", len(ms), ms)
	}
}

// Mutation: replace the wrong byte range in lineMutGen.apply and this fails
// by assertion.
func TestLineMutantsApply(t *testing.T) {
	ms, err := goLineMutants("m.go", []byte(lineMutSrc), allLinesChanged(13))
	if err != nil {
		t.Fatal(err)
	}
	var m *lineMutant
	for i := range ms {
		if ms[i].Line == 5 && ms[i].Op == "comparison/lt-to-le" {
			m = &ms[i]
			break
		}
	}
	if m == nil {
		t.Fatal("no (5 comparison/lt-to-le) mutant")
	}
	content := string(m.Content)
	if !strings.Contains(content, "a <= b && n > 0") {
		t.Errorf("mutant content lacks %q:\n%s", "a <= b && n > 0", content)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "m.go", m.Content, 0); err != nil {
		t.Fatalf("mutant does not parse: %v", err)
	}
	orig, got := strings.Split(lineMutSrc, "\n"), strings.Split(content, "\n")
	if len(orig) != len(got) {
		t.Fatalf("mutant has %d lines, want %d:\n%s", len(got), len(orig), content)
	}
	for i := range orig {
		if i == 4 { // line 5 is the edited one
			continue
		}
		if orig[i] != got[i] {
			t.Errorf("line %d changed: %q, want %q", i+1, got[i], orig[i])
		}
	}
}

// Mutation: change sampleIdx's index arithmetic and this fails by assertion.
func TestLineMutantsSample(t *testing.T) {
	if got := sampleIdx(10, 4); !slices.Equal(got, []int{0, 2, 5, 7}) {
		t.Errorf("sampleIdx(10, 4) = %v, want [0 2 5 7]", got)
	}
	if got := sampleIdx(3, 8); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("sampleIdx(3, 8) = %v, want all in order", got)
	}
	if got := sampleIdx(3, 0); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("sampleIdx(3, 0) = %v, want all in order", got)
	}
	if got := sampleIdx(0, 4); len(got) != 0 {
		t.Errorf("sampleIdx(0, 4) = %v, want none", got)
	}
}

// Mutation: drop a skip region from lineMutSkips, the generated-file check,
// the "C" import check or the panic exclusion, and this fails by assertion.
func TestLineMutantsSkips(t *testing.T) {
	all := func(src string) map[int]bool {
		return allLinesChanged(strings.Count(src, "\n"))
	}
	none := func(t *testing.T, name, src string) {
		t.Helper()
		ms, err := goLineMutants("m.go", []byte(src), all(src))
		if err != nil {
			t.Fatal(err)
		}
		if len(ms) != 0 {
			t.Errorf("%s: %d mutants, want none: %+v", name, len(ms), ms)
		}
	}
	// a generated file is skipped whole
	none(t, "generated", "// Code generated by hand. DO NOT EDIT.\n\npackage fx\n\nfunc G(n int) int {\n\tif n > 0 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n")
	// a file importing "C" is skipped whole
	none(t, "cgo", "package fx\n\nimport \"C\"\n\nfunc G(n int) int {\n\treturn 1\n}\n")
	// a package-level var initialiser is a skip region: the comparison inside
	// it would otherwise emit gt-to-ge
	none(t, "package var init", "package fx\n\nvar Limit = 5\nvar ready = Limit > 2\n")
	// a const declaration is a skip region
	none(t, "const", "package fx\n\nconst Limit = 5\nconst ok = Limit > 2\n")
	// an array length is a skip region
	none(t, "array length", "package fx\n\nconst Limit = 5\n\nvar arr [Limit]int\n")
	// a goto is a skip region (and the naked return has nothing to replace)
	none(t, "goto", "package fx\n\nfunc G() {\n\tgoto end\nend:\n\treturn\n}\n")
	// a panic statement is never a deletable call
	none(t, "panic", "package fx\n\nfunc G() {\n\tpanic(\"boom\")\n}\n")

	// a deleted call statement takes its import with it: the mutant's
	// content has no "fmt" import left
	src := "package fx\n\nimport \"fmt\"\n\nfunc F(n int) {\n\tfmt.Println(n)\n}\n"
	ms, err := goLineMutants("m.go", []byte(src), all(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Op != "statement-deletion/delete-call-statement" {
		t.Fatalf("got %d mutants %+v, want just the delete-call-statement", len(ms), ms)
	}
	if strings.Contains(string(ms[0].Content), `"fmt"`) {
		t.Errorf("mutant keeps the unused fmt import:\n%s", ms[0].Content)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "m.go", ms[0].Content, 0); err != nil {
		t.Errorf("mutant does not parse: %v", err)
	}
}

// isBigHead is the head m.go of the end-to-end fixtures: line 4 changed,
// with three mutants (return-true, return-false, gt-to-ge).
const isBigHead = "package fx\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n"

const isBigBase = "package fx\n\nfunc IsBig(x int) bool { return false }\n"

// Mutation: comment out r.lineMutants(ctx, t) in run() and this fails by
// assertion (no line_mutants report, no surviving_mutant findings).
func TestLineMutantsGo(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 3 || lm.Tried != 3 || lm.Killed != 1 || lm.Survived != 2 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 3, tried 3, killed 1, survived 2, not_built 0", lm)
	}
	// the one-sided test kills return-false only: return-true and gt-to-ge
	// survive and are reported, review-only
	var survivors []string
	for _, fi := range r.Findings {
		if fi.Detector != "surviving_mutant" {
			continue
		}
		survivors = append(survivors, fi.Text)
		if fi.File != "m.go" || fi.Line != 4 {
			t.Errorf("surviving_mutant at %s:%d, want m.go:4", fi.File, fi.Line)
		}
		if !fi.Review {
			t.Error("surviving_mutant is not review_only")
		}
	}
	if len(survivors) != 2 {
		t.Fatalf("%d surviving_mutant findings, want 2: %+v", len(survivors), r.Findings)
	}
	joined := strings.Join(survivors, "\n")
	for _, op := range []string{"return-true", "gt-to-ge"} {
		if !strings.Contains(joined, op) {
			t.Errorf("surviving_mutant texts lack %q: %s", op, joined)
		}
	}
	n := 0
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d line_mutants tried entries, want 1", n)
	}
}

// Mutation: comment out r.lineMutants(ctx, t) in run() and this fails by
// assertion (no line_mutants report).
func TestLineMutantsAllKilled(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) || IsBig(10) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 3 || lm.Tried != 3 || lm.Killed != 3 || lm.Survived != 0 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 3, tried 3, killed 3, survived 0, not_built 0", lm)
	}
	for _, fi := range r.Findings {
		if fi.Detector == "surviving_mutant" {
			t.Errorf("unexpected surviving_mutant: %+v", fi)
		}
	}
}

// lineMutFindings collects the findings of one detector.
func lineMutFindings(r *report, det string) []finding {
	var out []finding
	for _, fi := range r.Findings {
		if fi.Detector == det {
			out = append(out, fi)
		}
	}
	return out
}

// lineMutRan: a run summary whose variant name ends with suffix exists.
func lineMutRan(r *report, suffix string) bool {
	for _, s := range r.Runs {
		if strings.HasSuffix(s.Variant, suffix) {
			return true
		}
	}
	return false
}

// A pre-existing test is not a target of the mutant runs, but each survivor
// is rechecked against the package's whole test set: old_test.go asserts
// IsBig(10) == false, which kills both mutants the one-sided new test misses
// (gt-to-ge and return-true). Neither is a surviving_mutant; line 4 gets one
// review-only possibly_duplicate_test note naming the old test.
// Mutation: drop the r.recheckSurvivors call in runLineMutants and this
// fails by assertion (survived 2, killed_by_existing 0, no note).
func TestLineMutantsPreexistingTest(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":      goMod,
		"m.go":        isBigBase,
		"old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigOld(t *testing.T) {\n\tif IsBig(10) != false { t.Fatal(\"old\") }\n}\n",
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 3 || lm.Tried != 3 || lm.Killed != 1 || lm.KilledByExisting != 2 || lm.Survived != 0 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 3, tried 3, killed 1, killed_by_existing 2, survived 0, not_built 0", lm)
	}
	if s := lineMutFindings(r, "surviving_mutant"); len(s) != 0 {
		t.Errorf("surviving_mutant findings %+v, want none: the old test kills every survivor", s)
	}
	d := lineMutFindings(r, "possibly_duplicate_test")
	if len(d) != 1 || d[0].File != "m.go" || d[0].Line != 4 || d[0].Test != "TestIsBigOld" || !d[0].Review || !strings.Contains(d[0].Text, "TestIsBigOld") {
		t.Errorf("possibly_duplicate_test findings %+v, want one review-only note at m.go:4 naming TestIsBigOld", d)
	}
	if !lineMutRan(r, "#full-confirm") {
		t.Errorf("no #full-confirm run: %+v", r.Runs)
	}
	var note string
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" {
			note = tr.Result
		}
	}
	if !strings.Contains(note, "1 killed, 2 killed by an existing test, 0 survived") {
		t.Errorf("line_mutants note %q lacks the killed-by-existing count", note)
	}
}

// The old test asserts IsBig(5) == false: it kills return-true but not
// gt-to-ge. One survivor is killed by an existing test, the other stays a
// surviving_mutant, and line 4 still has a survivor, so no duplicate note.
// Mutation: drop the r.recheckSurvivors call in runLineMutants and this
// fails by assertion (survived 2, killed_by_existing 0).
func TestLineMutantsExistingPartial(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":      goMod,
		"m.go":        isBigBase,
		"old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigSmall(t *testing.T) {\n\tif IsBig(5) { t.Fatal(\"small\") }\n}\n",
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Tried != 3 || lm.Killed != 1 || lm.KilledByExisting != 1 || lm.Survived != 1 {
		t.Errorf("line mutants %+v, want tried 3, killed 1, killed_by_existing 1, survived 1", lm)
	}
	s := lineMutFindings(r, "surviving_mutant")
	if len(s) != 1 || !strings.Contains(s[0].Text, "gt-to-ge") {
		t.Errorf("surviving_mutant findings %+v, want only gt-to-ge", s)
	}
	if d := lineMutFindings(r, "possibly_duplicate_test"); len(d) != 0 {
		t.Errorf("possibly_duplicate_test findings %+v, want none: line 4 still has a survivor", d)
	}
}

// An existing test that passes at head but never looks at the boundary
// (IsBig(100)) kills nothing: both survivors stay surviving_mutant findings
// after their #full runs.
// Mutation: drop the r.recheckSurvivors call in runLineMutants and this
// fails by assertion (no #full run); count every eligible failure of the
// #full run as a kill without the oFail check and it fails too.
func TestLineMutantsExistingNoKill(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":      goMod,
		"m.go":        isBigBase,
		"old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigHuge(t *testing.T) {\n\t_ = IsBig(100)\n}\n",
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Killed != 1 || lm.KilledByExisting != 0 || lm.Survived != 2 {
		t.Errorf("line mutants %+v, want killed 1, killed_by_existing 0, survived 2", lm)
	}
	if s := lineMutFindings(r, "surviving_mutant"); len(s) != 2 {
		t.Errorf("surviving_mutant findings %+v, want 2", s)
	}
	if !lineMutRan(r, "#full") {
		t.Errorf("no #full run of a survivor: %+v", r.Runs)
	}
}

// An existing test that fails at base, at head and under every mutant never
// kills: only a test that passed in the whole-unit head run can.
// Mutation: drop the tr.O == oPass check from existingPassing and this fails
// by assertion (TestAlwaysBroken kills both survivors); drop the
// r.recheckSurvivors call and it fails too (no head#full run).
func TestLineMutantsExistingFailsAtHead(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":      goMod,
		"m.go":        isBigBase,
		"old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAlwaysBroken(t *testing.T) {\n\t_ = IsBig(1)\n\tt.Fatal(\"broken\")\n}\n",
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.KilledByExisting != 0 || lm.Survived != 2 {
		t.Errorf("line mutants %+v, want killed_by_existing 0, survived 2", lm)
	}
	if d := lineMutFindings(r, "possibly_duplicate_test"); len(d) != 0 {
		t.Errorf("possibly_duplicate_test findings %+v, want none", d)
	}
	if !lineMutRan(r, "line_mutants head#full") {
		t.Errorf("no head#full run: %+v", r.Runs)
	}
}

// Survivors the pass budget reaches first keep their surviving_mutant and
// are counted in the note; nothing runs once the budget is spent.
// Mutation: drop the inBudget check at the top of the recheckSurvivors loop
// and this fails by assertion (a variant starts after the budget); drop the
// notRechecked suffix from lineMutantsResult and it fails by assertion.
func TestLineMutantsRecheckBudget(t *testing.T) {
	r := &runner{rc: &runCtx{opt: &options{maxMutants: 8, timeout: time.Minute}}, rep: &report{}}
	tl := lineMutTally{generated: 3, tried: 3, killed: 1, survivors: []lineMutant{{File: "m.go", Line: 4}, {File: "m.go", Line: 4}}}
	ts := []*target{{ad: goAdapter{}, key: "fx::TestA", unit: "fx"}}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("recheck ran a variant after the budget was spent: %v", p)
		}
	}()
	if err := r.recheckSurvivors(context.Background(), nil, ts, time.Now().Add(-2*time.Minute), &tl); err != nil {
		t.Fatal(err)
	}
	if len(tl.survivors) != 2 || tl.notRechecked != 2 || tl.killedByExisting != 0 {
		t.Errorf("tally %+v, want 2 survivors kept, 2 not rechecked", tl)
	}
	tl.survived = len(tl.survivors)
	note := lineMutantsResult(tl, 8, 0)
	if !strings.Contains(note, ", 2 survivors not rechecked at the time budget") || !strings.Contains(note, "1 killed, 0 killed by an existing test, 2 survived") {
		t.Errorf("note %q lacks the not-rechecked count or the counts", note)
	}
}

// Mutation: comment out r.lineMutants(ctx, t) in run() and this fails by
// assertion (no line_mutants note with the cap).
func TestLineMutantsCap(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run("--max-mutants", "1")
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	// the even sample of 3 under cap 1 keeps index 0: the return-true mutant,
	// which the one-sided test does not kill
	if lm.Generated != 3 || lm.Tried != 1 || lm.Killed != 0 || lm.Survived != 1 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 3, tried 1, killed 0, survived 1, not_built 0", lm)
	}
	var noted bool
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" && strings.Contains(tr.Result, "cap") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("line_mutants note lacks the cap: %+v", r.Tried)
	}
}

// Mutation: comment out r.lineMutants(ctx, t) in run() and this fails by
// assertion (no off note).
func TestLineMutantsOff(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants != nil {
		t.Errorf("line_mutants present under --no-line-mutants: %+v", *r.LineMutants)
	}
	var noted bool
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" && strings.HasPrefix(tr.Result, "off") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("line_mutants note does not start with off: %+v", r.Tried)
	}
	for _, fi := range r.Findings {
		if fi.Detector == "surviving_mutant" {
			t.Errorf("unexpected surviving_mutant under --no-line-mutants: %+v", fi)
		}
	}
}

// sumBase/sumHead: the changed lines are the counted loop and its counter —
// the delete-incdec mutant turns the loop into a hang (docs/limits.md).
const sumBase = "package fx\n\nfunc Sum(n int) int {\n\ttotal := 0\n\tfor idx := 0; idx <= n; idx++ {\n\t\ttotal += idx\n\t}\n\treturn total\n}\n"

const sumHead = "package fx\n\nfunc Sum(n int) int {\n\ts := 0\n\tfor i := 0; i < n; i++ {\n\t\ts += i\n\t}\n\treturn s\n}\n"

// The delete-incdec mutant of a counted loop hangs: go's own -timeout ends
// the mutant run and the timeout is a kill, not a build error; the run's own
// scaled timeout (lineMutRunTimeout) keeps the whole run far below --timeout
// instead of burning it. Mutation: classify the timeout as not built again,
// or drop the mutant-run timeout, and this fails by assertion.
func TestLineMutantsHangKilled(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   sumBase,
	}, map[string]string{
		"m.go":      sumHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) {\n\tif Sum(4) != 6 { t.Fatal(\"bad sum\") }\n}\n",
	})
	start := time.Now()
	r := f.run("--timeout", "90s")
	elapsed := time.Since(start)
	expect(t, r, "RED", map[string]string{"TestSum": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	// 4 mutants: negate-loop-condition, lt-to-le, delete-incdec on the loop
	// line, return-zero-numeric on the return. The three assertion kills are
	// fast; the hang costs its mutant timeout twice (run + confirm), never
	// the --timeout, and is killed: not one mutant is not_built or survived.
	lm := *r.LineMutants
	if lm.Generated != 4 || lm.Tried != 4 || lm.Killed != 4 || lm.Survived != 0 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 4, tried 4, killed 4, survived 0, not_built 0", lm)
	}
	if elapsed >= 45*time.Second {
		t.Errorf("run took %v, want far below the 90s --timeout", elapsed)
	}
}

// The line mutant pass runs only go targets: vitest/pytest targets would run
// unchanged (the operators edit Go source) and vouch for nothing. Only a
// vitest and a pytest target passed at head (the go target failed there), so
// the pass must skip for want of a go test instead of looking for mutation
// sites. Mutation: replace goTestTargets(r.headPassing()) with
// r.headPassing() in lineMutants and this fails by assertion.
func TestLineMutantsGoOnlyTargets(t *testing.T) {
	passed := func() *testReport {
		return &testReport{Head: []tres{{O: oPass}, {O: oPass}}}
	}
	failed := &testReport{Head: []tres{{O: oFail}, {O: oFail}}}
	r := &runner{
		rc:  &runCtx{opt: &options{maxMutants: 8, timeout: time.Minute}},
		rep: &report{},
		targets: []*target{
			{ad: goAdapter{}, key: "pkg:TestA", tr: failed},
			{ad: vitestAdapter{}, key: "pkg:spec", tr: passed()},
			{ad: pytestAdapter{}, key: "pkg:test_c", tr: passed()},
		},
	}
	if err := r.lineMutants(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, tr := range r.rep.Tried {
		if tr.Variant == "line_mutants" {
			notes = append(notes, tr.Result)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "no diff-derived go test passed at head") {
		t.Errorf("line_mutants notes %q, want one skip for want of a passing go test", notes)
	}
}

// A changed Go file in a second package that does not parse at head has no
// mutation site: the pass still runs for the parseable package and the
// tried note counts the skipped file.
// Mutation: drop the unreadable count from the note and this fails by
// assertion.
func TestLineMutantsUnreadableNote(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":   goMod,
		"fx/m.go":  isBigBase,
		"bad/b.go": "package bad\n\nfunc B(x int) bool { return x > 10 }\n",
	}, map[string]string{
		"fx/m.go":      isBigHead,
		"fx/m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
		"bad/b.go":     "package bad\n\nfunc B(x int) bool { return x > \n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 3 || lm.Tried != 3 || lm.Killed != 1 || lm.Survived != 2 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 3, tried 3, killed 1, survived 2, not_built 0", lm)
	}
	var noted string
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" {
			noted = tr.Result
		}
	}
	if !strings.Contains(noted, "1 changed Go files skipped: unreadable/unparsable") {
		t.Errorf("line_mutants note lacks the unreadable count: %q", noted)
	}
}

// --timeout is only the outer budget. For every (--timeout, head run) pair
// the pass either skips as inconclusive, naming the budget one mutant run
// needs, or runs with a go timer of max(goTimeoutMin, 4 x head) whose
// termination deadline (timer + runGrace) fits in --timeout.
// Mutation: cap lineMutRunTimeout by --timeout again, or drop the budget
// skip in lineMutants, and this fails by assertion.
func TestLineMutantsTimerBudget(t *testing.T) {
	const s = time.Second
	for _, c := range []struct {
		timeout, head time.Duration
		skip          bool
	}{
		{5 * s, 0, true},
		{10 * s, 6 * s, true},
		{25 * s, 6250 * time.Millisecond, true},
		{30 * s, 0, false},
		{30 * s, 2500 * time.Millisecond, false},
		{30 * s, 3 * s, true},
		{60 * s, 6 * s, false},
		{60 * s, 10 * s, false},
		{60 * s, 10100 * time.Millisecond, true},
		{10 * time.Minute, time.Minute, false},
	} {
		passed := &testReport{Head: []tres{{O: oPass}, {O: oPass}}}
		r := &runner{
			rc:      &runCtx{opt: &options{maxMutants: 8, timeout: c.timeout}},
			rep:     &report{},
			targets: []*target{{ad: goAdapter{}, key: "pkg:TestA", tr: passed}},
			headRun: c.head,
		}
		if err := r.lineMutants(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		note := ""
		for _, tr := range r.rep.Tried {
			if tr.Variant == "line_mutants" {
				note = tr.Result
			}
		}
		timer := r.lineMutRunTimeout()
		want := max(goTimeoutMin, 4*c.head)
		if timer != want {
			t.Errorf("--timeout %v, head %v: go timer %v, want %v (never shortened by --timeout)", c.timeout, c.head, timer, want)
		}
		if c.skip {
			need := fmt.Sprintf("needs --timeout >= %s", want+runGrace)
			if !strings.HasPrefix(note, "skipped, inconclusive") || !strings.Contains(note, need) {
				t.Errorf("--timeout %v, head %v: note %q, want an inconclusive skip that %s", c.timeout, c.head, note, need)
			}
			continue
		}
		// no prod file: a pass that went on stops at the mutation sites
		if !strings.HasPrefix(note, "skipped: no mutation site") {
			t.Errorf("--timeout %v, head %v: note %q, want the pass to run", c.timeout, c.head, note)
		}
		r.rc.mutTimeout = timer
		if k := r.rc.procTimeout(); k != timer+runGrace || k > c.timeout {
			t.Errorf("--timeout %v, head %v: deadline %v, want go timer %v + %v within --timeout", c.timeout, c.head, k, timer, runGrace)
		}
	}
}

// Incomplete evidence is inconclusive, never killed, survived or not built.
// One table over a mutant run, its candidates and their confirm run.
// Mutation: drop any one rule from judgeLineMutant (the cancelled or
// Deadline check, the setup-vs-build check, the incomplete-confirmation
// check), count FailedBuild without the "[build failed]" frame as BuildFail,
// or drop mergeEvidence from adoptRetry, and this fails by assertion.
func TestLineMutantEvidence(t *testing.T) {
	ta := &target{ad: goAdapter{}, key: "pkg:TestA", unit: "pkg"}
	tb := &target{ad: goAdapter{}, key: "pkg2:TestB", unit: "pkg2"}
	ts := []*target{ta, tb}
	pass := map[string]tres{"pkg:TestA": {O: oPass}, "pkg2:TestB": {O: oPass}}
	failA := map[string]tres{"pkg:TestA": {O: oFail}, "pkg2:TestB": {O: oPass}}
	buildErr := map[string]string{"pkg": "build failed", "pkg2": "build failed"}
	both := map[string]bool{"pkg": true, "pkg2": true}

	// A package-load error carries FailedBuild too; only the "[build failed]"
	// frame makes it a build failure (parseGoEvents).
	parse := func(frame string) runResult {
		ev := `{"Action":"output","Package":"fx/p","Output":"FAIL\tfx/p ` + frame + `\n"}` + "\n" +
			`{"Action":"fail","Package":"fx/p","FailedBuild":"fx/p"}` + "\n"
		res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
		parseGoEvents(procResult{Stdout: []byte(ev)}, map[string]string{"fx/p": "pkg"}, &res, "")
		res.UnitErr["pkg2"] = "build failed"
		res.mark(&res.BuildFail, "pkg2")
		return res
	}
	setup, build := parse("[setup failed]"), parse("[build failed]")

	// An isolated retry that hit oxred's deadline keeps Deadline (runVariant).
	retried := runResult{Tests: map[string]tres{"pkg:TestA": {O: oPass}}, UnitErr: map[string]string{}}
	adoptRetry(&retried, "pkg2:TestB", runResult{Tests: map[string]tres{"pkg2:TestB": {O: oPass}}, Deadline: true})

	for _, c := range []struct {
		name      string
		res       runResult
		cand      []*target
		again     runResult
		cancelled bool
		want      lineMutResult
	}{
		{"all pass", runResult{Tests: pass}, nil, runResult{}, false, lineMutSurvived},
		{"confirmed kill", runResult{Tests: failA}, []*target{ta}, runResult{Tests: failA}, false, lineMutKilled},
		{"failure did not repeat", runResult{Tests: failA}, []*target{ta}, runResult{Tests: pass}, false, lineMutSurvived},
		{"go timeout is a kill", runResult{Tests: map[string]tres{"pkg2:TestB": {O: oPass}}, GoTimeout: map[string]bool{"pkg": true}}, []*target{ta}, runResult{GoTimeout: map[string]bool{"pkg": true}}, false, lineMutKilled},
		{"all compile errors", runResult{UnitErr: buildErr, BuildFail: both}, nil, runResult{}, false, lineMutNotBuilt},
		{"build frame parsed", build, nil, runResult{}, false, lineMutNotBuilt},
		{"setup frame parsed", setup, nil, runResult{}, false, lineMutInconclusive},
		{"setup error beside a pass", runResult{Tests: map[string]tres{"pkg:TestA": {O: oPass}}, UnitErr: map[string]string{"pkg2": "package failed before any test ran (TestMain/init/setup)"}}, nil, runResult{}, false, lineMutInconclusive},
		{"deadline with a pass", runResult{Tests: map[string]tres{"pkg:TestA": {O: oPass}}, Deadline: true}, nil, runResult{}, false, lineMutInconclusive},
		{"deadline beside a confirmed kill", runResult{Tests: failA, Deadline: true}, []*target{ta}, runResult{Tests: failA}, false, lineMutInconclusive},
		{"confirm hit the deadline", runResult{Tests: failA}, []*target{ta}, runResult{Tests: failA, Deadline: true}, false, lineMutInconclusive},
		{"confirm interrupted after a pass", runResult{Tests: failA}, []*target{ta}, runResult{Tests: pass}, true, lineMutInconclusive},
		{"confirm setup error", runResult{Tests: failA}, []*target{ta}, runResult{UnitErr: map[string]string{"pkg": "package failed before any test ran (TestMain/init/setup)"}}, false, lineMutInconclusive},
		{"retry hit the deadline", retried, nil, runResult{}, false, lineMutInconclusive},
	} {
		r := &runner{rc: &runCtx{opt: &options{}}, rep: &report{}}
		got, _, err := r.judgeLineMutant(ts, c.res, c.cand, c.again, c.cancelled)
		if err != nil || got != c.want {
			t.Errorf("%s: %v (err %v), want %v", c.name, got, err, c.want)
		}
	}
}

// Every changed Go production file fails to parse at head: the pass has no
// mutation site, and its skip note still counts the skipped file.
// Mutation: drop unreadableNote from the no-site early return in lineMutants
// and this fails by assertion.
func TestLineMutantsAllUnreadableNote(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":   goMod,
		"fx/m.go":  "package fx\n\nfunc One() int { return 1 }\n",
		"bad/b.go": "package bad\n\nfunc B(x int) bool { return x > 10 }\n",
	}, map[string]string{
		"fx/m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 { t.Fatal(\"one\") }\n}\n",
		"bad/b.go":     "package bad\n\nfunc B(x int) bool { return x > \n",
	})
	r := f.run()
	var noted string
	for _, tr := range r.Tried {
		if tr.Variant == "line_mutants" {
			noted = tr.Result
		}
	}
	if !strings.HasPrefix(noted, "skipped: no mutation site") || !strings.Contains(noted, "1 changed Go files skipped: unreadable/unparsable") {
		t.Errorf("line_mutants note %q, want the no-site skip with the unreadable count", noted)
	}
}

// The delete-incdec mutant of Sum hangs; after 2 s the test binary stops
// itself (SIGSTOP), so go's own -timeout cannot fire and oxred's termination
// deadline ends the run. TestSumZero passed earlier in that run, so the
// mutant would read as survived without the deadline: it is inconclusive, not
// a kill, not "did not build". The other three mutants fail fast; at head the
// tests end in milliseconds and the stop never fires.
// Mutation: drop runResult.Deadline in parseGoEvents or its case in
// classifyLineMutant and this fails by assertion.
func TestLineMutantsDeadlineInconclusive(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   sumBase,
	}, map[string]string{
		"m.go": sumHead,
		"m_test.go": "package fx\n\nimport (\n\t\"os\"\n\t\"syscall\"\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestSumZero(t *testing.T) {\n\tif Sum(0) != 0 { t.Fatal(\"zero\") }\n}\n\n" +
			"func TestSum(t *testing.T) {\n\ttm := time.AfterFunc(2*time.Second, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGSTOP) })\n\tdefer tm.Stop()\n\tif Sum(4) != 6 { t.Fatal(\"bad sum\") }\n}\n",
	})
	// --timeout 120s: a 10 s go timer, a 30 s deadline, room for the pass.
	r := f.run("--timeout", "120s")
	if r.LineMutants == nil {
		t.Fatalf("no line_mutants report: %+v", r.Tried)
	}
	lm := *r.LineMutants
	if lm.Generated != 4 || lm.Tried != 4 || lm.Killed != 3 || lm.Inconclusive != 1 || lm.NotBuilt != 0 || lm.Survived != 0 {
		t.Errorf("line mutants %+v, want generated 4, tried 4, killed 3, inconclusive 1, not_built 0, survived 0", lm)
	}
}
