// SPDX-License-Identifier: Apache-2.0

package main

// Line mutants: pure generation/apply/sampling tests plus end-to-end fixtures
// through newFixture (no pytest or Vitest runner needed).

import (
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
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

func TestLineMutantsGenerate(t *testing.T) {
	ms, err := goLineMutants("m.go", []byte(lineMutSrc), allLinesChanged(13))
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		line         int
		op, from, to string
	}
	wants := []want{
		{5, "flip_comparison", "<", "<="},
		{5, "flip_comparison", ">", ">="},
		{5, "negate_condition", "", ""},
		{6, "delete_statement", "", ""},
		{7, "delete_statement", "", ""},
		{9, "flip_comparison", ">", ">="},
		{9, "negate_condition", "", ""},
		{10, "delete_statement", "", ""},
		{12, "zero_return", "", "*new(int), *new(error)"},
	}
	if len(ms) != len(wants) {
		for _, m := range ms {
			t.Logf("mutant: %s:%d %s %q -> %q", m.File, m.Line, m.Op, m.From, m.To)
		}
		t.Fatalf("%d mutants, want %d", len(ms), len(wants))
	}
	for i, w := range wants {
		m := ms[i]
		if m.Line != w.line || m.Op != w.op {
			t.Errorf("mutant %d: line %d op %s, want line %d op %s", i, m.Line, m.Op, w.line, w.op)
		}
		if w.from != "" && m.From != w.from {
			t.Errorf("mutant %d (%s): From %q, want %q", i, m.Op, m.From, w.from)
		}
		if w.to != "" && m.To != w.to {
			t.Errorf("mutant %d (%s): To %q, want %q", i, m.Op, m.To, w.to)
		}
		if m.Op == "negate_condition" && m.To != "!("+m.From+")" {
			t.Errorf("mutant %d: To %q is not !(%q)", i, m.To, m.From)
		}
		if m.Op == "delete_statement" && m.To != "" {
			t.Errorf("mutant %d: delete To %q, want empty", i, m.To)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), "m.go", m.Content, 0); err != nil {
			t.Errorf("mutant %d does not parse: %v", i, err)
		}
	}
	for _, m := range ms {
		if m.Line == 4 {
			t.Errorf("line 4 (n := a, a := definition) got a mutant: %s", m.Op)
		}
	}
	// only line 12 changed: just the zero_return
	only := map[int]bool{12: true}
	ms, err = goLineMutants("m.go", []byte(lineMutSrc), only)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Line != 12 || ms[0].Op != "zero_return" {
		t.Errorf("changed {12}: got %d mutants %+v, want just the zero_return at line 12", len(ms), ms)
	}
}

func TestLineMutantsApply(t *testing.T) {
	ms, err := goLineMutants("m.go", []byte(lineMutSrc), allLinesChanged(13))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 {
		t.Fatal("no mutants")
	}
	m := ms[0] // the (5 flip "<") mutant
	if m.Line != 5 || m.Op != "flip_comparison" || m.From != "<" || m.To != "<=" {
		t.Fatalf("first mutant: line %d %s %q -> %q, want line 5 flip_comparison < -> <=", m.Line, m.Op, m.From, m.To)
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

func TestLineMutantsSample(t *testing.T) {
	if got := sampleLineMutants(10, 4); !slices.Equal(got, []int{0, 2, 5, 7}) {
		t.Errorf("sample(10, 4) = %v, want [0 2 5 7]", got)
	}
	if got := sampleLineMutants(3, 8); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("sample(3, 8) = %v, want all in order", got)
	}
	if got := sampleLineMutants(0, 4); len(got) != 0 {
		t.Errorf("sample(0, 4) = %v, want none", got)
	}
}

// The boundary flip survives a one-sided test; the zero return is killed.
// Review-only: the verdict stays RED either way.
func TestLineMutantsGo(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc IsBig(x int) bool { return false }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 2 || lm.Tried != 2 || lm.Killed != 1 || lm.Survived != 1 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 2, tried 2, killed 1, survived 1, not_built 0", lm)
	}
	var survivors int
	for _, fi := range r.Findings {
		if fi.Detector != "surviving_mutant" {
			continue
		}
		survivors++
		if fi.File != "m.go" || fi.Line != 4 {
			t.Errorf("surviving_mutant at %s:%d, want m.go:4", fi.File, fi.Line)
		}
		if !fi.Review {
			t.Error("surviving_mutant is not review_only")
		}
		if !strings.Contains(fi.Text, "flip_comparison") {
			t.Errorf("surviving_mutant text %q lacks flip_comparison", fi.Text)
		}
	}
	if survivors != 1 {
		t.Errorf("%d surviving_mutant findings, want 1: %+v", survivors, r.Findings)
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

// A test that sees the boundary: both mutants die, no survivor.
func TestLineMutantsAllKilled(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc IsBig(x int) bool { return false }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) || IsBig(10) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Killed != 2 || lm.Survived != 0 {
		t.Errorf("line mutants %+v, want killed 2, survived 0", lm)
	}
	for _, fi := range r.Findings {
		if fi.Detector == "surviving_mutant" {
			t.Errorf("unexpected surviving_mutant: %+v", fi)
		}
	}
}

// --max-mutants caps this pass separately: the first mutant in order is the
// surviving flip.
func TestLineMutantsCap(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc IsBig(x int) bool { return false }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run("--max-mutants", "1")
	expect(t, r, "RED", map[string]string{"TestIsBigAbove": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.Generated != 2 || lm.Tried != 1 || lm.Killed != 0 || lm.Survived != 1 || lm.NotBuilt != 0 {
		t.Errorf("line mutants %+v, want generated 2, tried 1, killed 0, survived 1, not_built 0", lm)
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

func TestLineMutantsOff(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc IsBig(x int) bool { return false }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n",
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
