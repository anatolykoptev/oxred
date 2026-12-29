// SPDX-License-Identifier: Apache-2.0

package main

// Line mutants: pure generation/apply/sampling tests plus end-to-end fixtures
// through newFixture (no pytest or Vitest runner needed). The expected
// mutant lists are the reference tool's (go-mutants, commit e7e4105e82f9,
// the four ported families) measured on the same sources.

import (
	"bytes"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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

// Mutation: switching lineMutGen.lineOf back to fset.Position (the adjusted
// position) fails this by assertion — (a) loses its mutant and (b) gains one.
func TestLineMutantsIgnoreLineDirectives(t *testing.T) {
	// Physical lines: 1 package fx, 3 the directive, 4 the func, 5 the
	// comparison. The directive renames line 4 to the logical 900, so the
	// comparison's logical line is 901.
	src := "package fx\n\n//line fx.go:900\nfunc G(a, b int) bool {\n\tif a < b {\n\t\treturn true\n\t}\n\treturn false\n}\n"

	// (a) the diff's changed lines are physical: line 5 changed emits the
	// mutant, anchored on the physical line 5 (not the logical 901).
	ms, err := goLineMutants("m.go", []byte(src), map[int]bool{5: true})
	if err != nil {
		t.Fatal(err)
	}
	// the if emits both its operators, each anchored on the physical line 5
	wantOps := []string{"condition-negation/negate-condition", "comparison/lt-to-le"}
	if len(ms) != len(wantOps) {
		t.Fatalf("changed {5}: got %d mutants %+v, want %d at physical line 5", len(ms), ms, len(wantOps))
	}
	for i, op := range wantOps {
		if ms[i].Line != 5 || ms[i].Op != op {
			t.Errorf("mutant %d: line %d op %s, want line 5 op %s", i, ms[i].Line, ms[i].Op, op)
		}
	}

	// (b) the directive's logical line number must not match a site: 901 is
	// no physical line of the file, so nothing is mutated.
	ms, err = goLineMutants("m.go", []byte(src), map[int]bool{901: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 0 {
		t.Errorf("changed {901}: got %d mutants %+v, want none (901 is a logical line the directive invented)", len(ms), ms)
	}
}

// boundaryClasses generates the mutants of src and classifies every ordering
// comparison swap, in source order, as "status/reason" ("/" for unknown).
func boundaryClasses(t *testing.T, src string) []string {
	t.Helper()
	ms, err := goLineMutants("m.go", []byte(src), allLinesChanged(strings.Count(src, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		status, reason := classifyEquivalence([]byte(src), m, types.SizesFor("gc", "amd64"))
		if boundaryMutant(m) {
			out = append(out, status+"/"+reason)
		} else {
			if status != "" || reason != "" {
				t.Errorf("%s classified %q %q, want unknown", m.Op, status, reason)
			}
		}
	}
	return out
}

// Mutation: drop the integer, privacy, identical-type or next-statement check
// of the proof and a counterexample below fails by assertion.
func TestClassifyEquivalenceProof(t *testing.T) {
	const (
		no      = "/"
		returns = "equivalent/equal_return_values"
		noop    = "equivalent/noop_assignment"
		assigns = "equivalent/equal_assignments"
	)
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{"max", "func F(a, b int) int {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{returns}},
		{"min else", "func F(a, b uint8) uint8 {\n\tif (a <= b) {\n\t\treturn (a)\n\t} else {\n\t\treturn b\n\t}\n}\n", []string{returns}},
		{"second result", "func F(a, b int, err error) (int, error) {\n\tif a >= b {\n\t\treturn a, err\n\t}\n\treturn b, err\n}\n", []string{returns}},
		{"constant", "const top = 9\n\nfunc F(a int) int {\n\tif a > top {\n\t\treturn 9\n\t}\n\treturn a\n}\n", []string{returns}},
		{"abs", "func F(a int) int {\n\tif a < 0 {\n\t\treturn -a\n\t}\n\treturn a\n}\n", []string{returns}},
		{"running max", "func F(xs []int) int {\n\tm := 0\n\tfor _, x := range xs {\n\t\tif x > m {\n\t\t\tm = x\n\t\t}\n\t}\n\treturn m\n}\n", []string{noop}},
		{"clamp", "func F(a int) int {\n\tif a < 0 {\n\t\ta = 0\n\t}\n\treturn a\n}\n", []string{noop}},
		{"both assign", "func F(a, b int) (m int) {\n\tif a < b {\n\t\tm = b\n\t} else {\n\t\tm = a\n\t}\n\treturn\n}\n", []string{assigns}},
		{"two sites on a line", "func F(a, b int) int {\n\tif a > 5 { b++ }; if a > b { return a }; return b\n}\n", []string{no, returns}},
		{"line directive", "//line x.go:90\nfunc F(a, b int) int {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{returns}},

		{"different values", "func F(a, b int) int {\n\tif a > b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n", []string{no}},
		{"wrong constant", "func F(a int) int {\n\tif a > 9 {\n\t\treturn 8\n\t}\n\treturn a\n}\n", []string{no}},
		{"negated nonzero", "func F(a, b int) int {\n\tif a < b {\n\t\treturn -a\n\t}\n\treturn b\n}\n", []string{no}},
		{"float", "func F(a, b float64) float64 {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"string", "func F(a, b string) string {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"named type", "type T int\n\nfunc F(a, b T) T {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"type parameter", "func F[T int | float64](a, b T) T {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"shadowed int", "type int float64\n\nfunc F(a, b int) int {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"unresolved type", "func F(a, b Other) Other {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"interface result", "func F(a int8) any {\n\tif a > 5 {\n\t\treturn a\n\t}\n\treturn 5\n}\n", []string{no}},
		{"shadowed operand", "func F(a, b int) int {\n\tif a := a + 0; a > b {\n\t\treturn b\n\t}\n\treturn a\n}\n", []string{no}},
		{"call operand", "func g() int { return 1 }\n\nfunc F(b int) int {\n\tif g() > b {\n\t\treturn g()\n\t}\n\treturn b\n}\n", []string{no}},
		{"statement between", "func F(a, b int) int {\n\tif a > b {\n\t\treturn a\n\t}\n\tb++\n\treturn b\n}\n", []string{no}},
		{"side effect in branch", "func F(a, b int, p *int) int {\n\tif a > b {\n\t\t*p = 1\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
		{"package variable", "var m int\n\nfunc F(a int) {\n\tif a > m {\n\t\tm = a\n\t}\n}\n", []string{no}},
		{"captured", "func F(a int) func() int {\n\tm := 0\n\tg := func() int { return m }\n\tif a > m {\n\t\tm = a\n\t}\n\treturn g\n}\n", []string{no}},
		{"address taken", "func F(a int, g func(*int)) {\n\tm := 0\n\tg(&m)\n\tif a > m {\n\t\tm = a\n\t}\n}\n", []string{no}},
		{"other target", "func F(a, b int) (m int) {\n\tif a > b {\n\t\tm = a\n\t}\n\treturn m\n}\n", []string{no}},
		{"compound condition", "func F(a, b int, g func() bool) int {\n\tif a > b && g() {\n\t\treturn a\n\t}\n\treturn b\n}\n", []string{no}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := boundaryClasses(t, "package fx\n\n"+tc.src); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A mutant that does not match the operator at its position is unknown.
func TestClassifyEquivalenceMatchesTheSite(t *testing.T) {
	src := []byte("package fx\n\nfunc F(a, b int) int {\n\tif a > b {\n\t\treturn a\n\t}\n\treturn b\n}\n")
	good := lineMutant{Line: 4, Column: 7, Op: "comparison/gt-to-ge", From: ">", To: ">="}
	if status, _ := classifyEquivalence(src, good, types.SizesFor("gc", "amd64")); status != "equivalent" {
		t.Fatalf("matching mutant: status %q, want equivalent", status)
	}
	for name, edit := range map[string]func(*lineMutant){
		"line":   func(m *lineMutant) { m.Line++ },
		"column": func(m *lineMutant) { m.Column++ },
		"op":     func(m *lineMutant) { m.Op = "comparison/lt-to-le" },
		"from":   func(m *lineMutant) { m.From = "<" },
		"to":     func(m *lineMutant) { m.To = "<" },
	} {
		m := good
		edit(&m)
		if status, reason := classifyEquivalence(src, m, types.SizesFor("gc", "amd64")); status != "" || reason != "" {
			t.Errorf("wrong %s: got %q %q, want unknown", name, status, reason)
		}
	}
}

// joinCandidateSrc has two guards: the whole join, then a decimal reading.
// Its helpers live in a sibling file, as they may in a real package.
const joinCandidateSrc = `package fx

import "strings"

func readings(text, mark string) []string {
	chunks, gaps := cut(text)
	count := len(chunks)
	var found []string
	if count > 1 && same(gaps) && triples(chunks[1:]) {
		found = append(found, tidy(mark+strings.Join(chunks, "")))
	}
	if count > 1 && short(chunks) {
		found = append(found, tidy(mark+strings.Join(chunks[:count-1], "")+"."+chunks[count-1]))
	}
	if found == nil {
		if count == 1 {
			found = []string{tidy(text)}
		} else {
			found = []string{text}
		}
	}
	return found
}
`

// Each variant breaks one part of the shape singleJoin looks for: none may be
// tagged.
func TestClassifyEquivalenceJoinCandidate(t *testing.T) {
	const candidate = "candidate/single_element_join_fallback"
	if got := boundaryClasses(t, joinCandidateSrc); !slices.Equal(got, []string{candidate, "/"}) {
		t.Fatalf("got %q, want the first guard only as a candidate", got)
	}
	for _, tc := range []struct{ name, old, repl string }{
		{"separator", `strings.Join(chunks, "")`, `strings.Join(chunks, ",")`},
		{"unrelated join", `strings.Join(chunks, "")`, `strings.Join(gaps, "")`},
		{"not the strings package", `import "strings"`, `import strings "example.invalid/strings"`},
		{"other helper in fallback", `[]string{tidy(text)}`, `[]string{clean(text)}`},
		{"no helper in fallback", `[]string{tidy(text)}`, `[]string{text}`},
		{"other text in fallback", `[]string{tidy(text)}`, `[]string{tidy(mark)}`},
		{"fallback for two", `count == 1`, `count == 2`},
		{"not nil at the guard", `var found []string`, `found := []string{text}`},
		{"filled before the guard", "var found []string\n", "var found []string\n\tfound = append(found, text)\n"},
		{"count of another slice", `count := len(chunks)`, `count := len(gaps)`},
		{"count changed", "var found []string\n", "var found []string\n\tcount++\n"},
		{"chunks changed", "var found []string\n", "var found []string\n\tchunks[0] = mark\n"},
		{"no tail check", `triples(chunks[1:])`, `triples(chunks)`},
		{"single element read between", `count > 1 && short(chunks)`, `short(chunks)`},
		{"no fallback", `if found == nil {`, `if found != nil {`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Count(joinCandidateSrc, tc.old) != 1 {
				t.Fatalf("%q must occur once in the fixture", tc.old)
			}
			for i, got := range boundaryClasses(t, strings.Replace(joinCandidateSrc, tc.old, tc.repl, 1)) {
				if got != "/" {
					t.Errorf("guard %d: got %q, want unknown", i, got)
				}
			}
		})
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
	return lineMutRuns(r, "", suffix) > 0
}

// lineMutRuns counts the run summaries whose variant name has prefix and
// suffix.
func lineMutRuns(r *report, prefix, suffix string) int {
	n := 0
	for _, s := range r.Runs {
		if strings.HasPrefix(s.Variant, prefix) && strings.HasSuffix(s.Variant, suffix) {
			n++
		}
	}
	return n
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

// Two packages a and b each hold a pre-existing TestDup at base, both
// asserting IsBig(10) == false of the production package m, plus a holds a
// pre-existing TestIsBigOld of the same assertion; the PR adds one-sided
// tests to both packages. Both survivors of m/m.go:4 are killed by all
// three old tests: the note names the two TestDup entries package-qualified
// (a bare TestDup would be one name for two different tests) and the
// unique TestIsBigOld bare.
// Mutation: revert judgeFull to the bare name (the `_, n := splitKey(k)`
// form) and this fails by assertion (the two TestDup collapse into one).
func TestLineMutantsDuplicateNoteKeepsUnit(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":        goMod,
		"m/m.go":        "package m\n\nfunc IsBig(x int) bool { return false }\n",
		"a/old_test.go": "package a\n\nimport (\n\t\"testing\"\n\n\t\"fx/m\"\n)\n\nfunc TestDup(t *testing.T) {\n\tif m.IsBig(10) != false { t.Fatal(\"dup a\") }\n}\n\nfunc TestIsBigOld(t *testing.T) {\n\tif m.IsBig(10) { t.Fatal(\"old\") }\n}\n",
		"b/old_test.go": "package b\n\nimport (\n\t\"testing\"\n\n\t\"fx/m\"\n)\n\nfunc TestDup(t *testing.T) {\n\tif m.IsBig(10) != false { t.Fatal(\"dup b\") }\n}\n",
	}, map[string]string{
		"m/m.go":        "package m\n\nfunc IsBig(x int) bool {\n\treturn x > 10\n}\n",
		"a/new_test.go": "package a\n\nimport (\n\t\"testing\"\n\n\t\"fx/m\"\n)\n\nfunc TestNewA(t *testing.T) {\n\tif !m.IsBig(20) { t.Fatal(\"big\") }\n}\n",
		"b/new_test.go": "package b\n\nimport (\n\t\"testing\"\n\n\t\"fx/m\"\n)\n\nfunc TestNewB(t *testing.T) {\n\tif !m.IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestNewA": vRed, "TestNewB": vRed})
	if r.LineMutants == nil {
		t.Fatal("no line_mutants report")
	}
	lm := *r.LineMutants
	if lm.KilledByExisting != 2 || lm.Survived != 0 {
		t.Errorf("line mutants %+v, want killed_by_existing 2, survived 0", lm)
	}
	d := lineMutFindings(r, "possibly_duplicate_test")
	want := "a::TestDup, b::TestDup, TestIsBigOld"
	if len(d) != 1 || d[0].File != "m/m.go" || d[0].Line != 4 || d[0].Test != want {
		t.Errorf("possibly_duplicate_test findings %+v, want one note at m/m.go:4 naming %q", d, want)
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
	// one #full run per survivor, the head baseline not counted
	if n := lineMutRuns(r, "line_mutant ", "#full"); n != 2 {
		t.Errorf("%d mutant #full runs, want 2: %+v", n, r.Runs)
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

// isBigAboveTest is the one-sided new test of the IsBig fixtures.
const isBigAboveTest = "package fx\n\nimport \"testing\"\n\nfunc TestIsBigAbove(t *testing.T) {\n\tif !IsBig(20) { t.Fatal(\"big\") }\n}\n"

// A seeded fuzz target the PR adds is no target of the diff parse; its seed
// fails under both survivors. It did not exist at the merge base, so it never
// kills. Its body holds no assertion pattern oxred recognises (a panic), so the
// early unidentified-assertion exit does not end the run before the mutants.
// Mutation: drop the base-function check from existingPassing and this
// fails by assertion (killed_by_existing 2).
func TestLineMutantsNewFuzzNotExisting(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
	}, map[string]string{
		"m.go": isBigHead,
		"m_test.go": isBigAboveTest + "\nfunc FuzzIsBig(f *testing.F) {\n\tf.Add(10)\n\tf.Fuzz(func(t *testing.T, x int) {\n" +
			"\t\tif IsBig(x) && x <= 10 { panic(\"small\") }\n\t})\n}\n",
	})
	r := f.run("--no-p2p")
	if r.LineMutants == nil {
		t.Fatalf("no line_mutants report: %+v", r.Tried)
	}
	lm := *r.LineMutants
	if lm.KilledByExisting != 0 || lm.Survived != 2 {
		t.Errorf("line mutants %+v, want killed_by_existing 0, survived 2: FuzzIsBig is new in the PR", lm)
	}
	if d := lineMutFindings(r, "possibly_duplicate_test"); len(d) != 0 {
		t.Errorf("possibly_duplicate_test findings %+v, want none", d)
	}
}

// TestUsesReady passes only after TestSetReady ran in the same binary, and
// fails once (a marker file) when IsBig(10) is true. Under gt-to-ge it
// fails in the mutant's #full run; a confirmation that ran it alone would
// fail for want of the setup test and credit a kill on a flaky failure. The
// #full-confirm run repeats the whole selection, where it passes.
// Mutation: confirm with only the candidate keys (only = their keys) in
// fullKill and this fails by assertion (killed_by_existing 1).
func TestLineMutantsConfirmSameSelection(t *testing.T) {
	marker := fmt.Sprintf("oxred-fixture-marker-%d", time.Now().UnixNano())
	old := "package fx\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\nvar ready bool\n\n" +
		"func TestSetReady(t *testing.T) { ready = true }\n\n" +
		"func TestUsesReady(t *testing.T) {\n\tif !ready { t.Fatal(\"setup missing\") }\n" +
		"\tif IsBig(10) {\n\t\tp := filepath.Join(os.TempDir(), \"" + marker + "\")\n" +
		"\t\tif _, err := os.Stat(p); err != nil {\n\t\t\t_ = os.WriteFile(p, nil, 0o644)\n\t\t\tt.Fatal(\"first\")\n\t\t}\n\t}\n}\n"
	f := newFixture(t, map[string]string{
		"go.mod":      goMod,
		"m.go":        isBigBase,
		"old_test.go": old,
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": isBigAboveTest,
	})
	r := f.run()
	if r.LineMutants == nil {
		t.Fatalf("no line_mutants report: %+v", r.Tried)
	}
	lm := *r.LineMutants
	if lm.KilledByExisting != 0 || lm.Survived != 2 {
		t.Errorf("line mutants %+v, want killed_by_existing 0, survived 2: the failure did not repeat in the same selection", lm)
	}
	if n := lineMutRuns(r, "line_mutant ", "#full-confirm"); n != 1 {
		t.Errorf("%d #full-confirm runs, want 1 (the failure must be confirmed): %+v", n, r.Runs)
	}
}

// judgeFull: a kill needs the same eligible key to fail in #full and in
// #full-confirm; a deadline is no evidence, and when the pass budget is gone
// the survivor is unfinished. Mutation: accept any eligible failure in the
// confirm run, or report a deadline-cut recheck as checked, and this fails
// by assertion.
func TestLineMutantsJudgeFull(t *testing.T) {
	el := map[string]bool{"fx::TestA": true, "fx::TestB": true}
	failA := runResult{Tests: map[string]tres{"fx::TestA": {O: oFail}, "fx::TestB": {O: oPass}}}
	failB := runResult{Tests: map[string]tres{"fx::TestA": {O: oPass}, "fx::TestB": {O: oFail}}}
	failBoth := runResult{Tests: map[string]tres{"fx::TestA": {O: oFail}, "fx::TestB": {O: oFail}}}
	failC := runResult{Tests: map[string]tres{"fx::TestC": {O: oFail}}}
	cut := runResult{Deadline: true, Tests: map[string]tres{"fx::TestA": {O: oFail}}}
	for _, c := range []struct {
		name          string
		full, confirm runResult
		budget        bool
		want          []string
		checked       bool
	}{
		{"same key twice", failA, failA, true, []string{"fx::TestA"}, true},
		{"other key in confirm", failA, failB, true, nil, true},
		{"both keys twice", failBoth, failBoth, true, []string{"fx::TestA", "fx::TestB"}, true},
		{"not eligible", failC, failC, true, nil, true},
		{"confirm cut, budget gone", failA, cut, false, nil, false},
		{"full cut, budget left", cut, runResult{}, true, nil, true},
	} {
		got, checked, err := judgeFull(el, c.full, c.confirm, c.budget)
		if err != nil || !slices.Equal(got, c.want) || checked != c.checked {
			t.Errorf("%s: %v checked %v (err %v), want %v checked %v", c.name, got, checked, err, c.want, c.checked)
		}
	}
}

// Inside the pass every test command's termination deadline is clamped to
// the pass's absolute end. Mutation: drop the passDeadline clamp from
// procTimeout and this fails by assertion.
func TestLineMutantsPassDeadline(t *testing.T) {
	rc := &runCtx{opt: &options{timeout: 10 * time.Minute}, mutTimeout: time.Minute}
	if d := rc.procTimeout(); d != time.Minute+runGrace {
		t.Fatalf("no pass deadline: %v, want %v", d, time.Minute+runGrace)
	}
	rc.passDeadline = time.Now().Add(5 * time.Second)
	if d := rc.procTimeout(); d > 5*time.Second || d <= 0 {
		t.Errorf("5 s before the pass deadline: %v, want at most 5s", d)
	}
	rc.passDeadline = time.Now().Add(-time.Second)
	if d := rc.procTimeout(); d != time.Millisecond {
		t.Errorf("past the pass deadline: %v, want 1ms (a timer, never none)", d)
	}
}

// The PR changes package fx and adds its only test to package use; the old
// test of fx kills both survivors. The recheck runs the mutant's own package
// too. Mutation: drop the mutant's own package from fullUnits and this fails
// by assertion (killed_by_existing 0).
func TestLineMutantsOwnPackage(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":         goMod,
		"fx/m.go":        isBigBase,
		"fx/old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestIsBigOld(t *testing.T) {\n\tif IsBig(10) { t.Fatal(\"old\") }\n}\n",
	}, map[string]string{
		"fx/m.go":         isBigHead,
		"use/use_test.go": "package use\n\nimport (\n\t\"testing\"\n\n\t\"fx/fx\"\n)\n\nfunc TestUseBig(t *testing.T) {\n\tif !fx.IsBig(20) { t.Fatal(\"big\") }\n}\n",
	})
	r := f.run()
	if r.LineMutants == nil {
		t.Fatalf("no line_mutants report: %+v", r.Tried)
	}
	lm := *r.LineMutants
	if lm.KilledByExisting != 2 || lm.Survived != 0 {
		t.Errorf("line mutants %+v, want killed_by_existing 2, survived 0", lm)
	}
}

// Three old tests kill the survivors of line 4: TestSmallFive only
// return-true, TestTenNotFive only gt-to-ge, TestBoundaryTen both (it sorts
// first, so the other two are only ever second killers, and gt-to-ge is the
// second mutant). The note names all three.
// Mutation: name only the first killer of a mutant, or only the first
// mutant's killers, and this fails by assertion.
func TestLineMutantsAllKillersNamed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   isBigBase,
		"old_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSmallFive(t *testing.T) {\n\tif IsBig(5) { t.Fatal(\"five\") }\n}\n\n" +
			"func TestBoundaryTen(t *testing.T) {\n\tif IsBig(10) { t.Fatal(\"ten\") }\n}\n\n" +
			"func TestTenNotFive(t *testing.T) {\n\tif IsBig(10) && !IsBig(5) { t.Fatal(\"ten, not five\") }\n}\n",
	}, map[string]string{
		"m.go":      isBigHead,
		"m_test.go": isBigAboveTest,
	})
	r := f.run()
	d := lineMutFindings(r, "possibly_duplicate_test")
	if len(d) != 1 || !strings.Contains(d[0].Text, "TestSmallFive") || !strings.Contains(d[0].Text, "TestBoundaryTen") || !strings.Contains(d[0].Text, "TestTenNotFive") || !strings.Contains(d[0].Note, "sampled") {
		t.Errorf("possibly_duplicate_test findings %+v, want one note naming TestBoundaryTen, TestSmallFive and TestTenNotFive, qualified to sampled mutants", d)
	}
}

// possibly_duplicate_test is advisory: --fail-on refuses it, so the line
// mutant pass can never turn a verdict through it. Mutation: drop the
// advisoryOnly check from parseFailOn and this fails by assertion.
func TestLineMutantsDuplicateNotGateable(t *testing.T) {
	if _, err := parseFailOn("possibly_duplicate_test"); err == nil || !strings.Contains(err.Error(), "advisory") {
		t.Errorf("--fail-on possibly_duplicate_test: err %v, want an advisory-only refusal", err)
	}
	if _, err := parseFailOn("surviving_mutant"); err != nil {
		t.Errorf("--fail-on surviving_mutant: %v, want accepted", err)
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

// slowEmptyRunner is a stub adapter whose run sleeps 150ms and reports no
// tests, so no pre-existing test passes at head and eligible comes out empty.
type slowEmptyRunner struct{}

func (slowEmptyRunner) name() string            { return "slow-empty" }
func (slowEmptyRunner) owns(string) bool        { return true }
func (slowEmptyRunner) unit(path string) string { return path }
func (slowEmptyRunner) parse(context.Context, *runCtx, string, []byte) (parsed, error) {
	return parsed{}, nil
}
func (slowEmptyRunner) cover(context.Context, *runCtx, []string, []string, map[string][]int) (coverResult, error) {
	return coverResult{}, nil
}
func (slowEmptyRunner) scope(context.Context, *runCtx, string) []string { return nil }
func (slowEmptyRunner) run(context.Context, *runCtx, []string, []string) (runResult, error) {
	time.Sleep(150 * time.Millisecond)
	return runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}, nil
}

// The lazy head#full baseline runs first inside recheckSurvivors: when it
// spends the remaining pass budget, the survivors it leaves unrechecked
// count in tl.notRechecked even though no eligible test came out of it.
// Mutation: move the len(eligible) == 0 check ahead of the !inBudget() check
// after the head run in recheckSurvivors and the budget-spent case fails by
// assertion (notRechecked stays 0).
func TestLineMutantsBaselineUsesTheBudget(t *testing.T) {
	stub := slowEmptyRunner{}
	for _, tc := range []struct {
		name             string
		timeout          time.Duration
		wantNotRechecked int
	}{
		{"head baseline spends the budget", 100 * time.Millisecond, 2},
		{"head baseline within the budget", time.Minute, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &runner{rc: &runCtx{opt: &options{timeout: tc.timeout}}, rep: &report{}, ads: []adapter{stub}}
			tr := &tree{dir: t.TempDir(), touched: map[string]bool{}}
			ts := []*target{{ad: stub, key: "fx::TestA", unit: "fx"}}
			tl := lineMutTally{survivors: []lineMutant{{File: "m.go", Line: 4}, {File: "m.go", Line: 4}}}
			if err := r.recheckSurvivors(context.Background(), tr, ts, time.Now(), &tl); err != nil {
				t.Fatal(err)
			}
			if tl.notRechecked != tc.wantNotRechecked || len(tl.survivors) != 2 || tl.killedByExisting != 0 {
				t.Errorf("tally %+v, want 2 survivors kept, %d not rechecked, 0 killed by existing", tl, tc.wantNotRechecked)
			}
			if tc.wantNotRechecked == 2 {
				tl.survived = len(tl.survivors)
				if note := lineMutantsResult(tl, 8, 0); !strings.Contains(note, "2 survivors not rechecked at the time budget") {
					t.Errorf("note %q lacks the not-rechecked count", note)
				}
			}
		})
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

// The whole package includes slow, unrelated tests. Measure both head runs
// through execute and observe the actual timers at the adapter boundary.
type timedSelection struct {
	slowEmptyRunner
	timers []time.Duration
}

func (a *timedSelection) run(_ context.Context, rc *runCtx, _, only []string) (runResult, error) {
	result := oPass
	if rc.mutTimeout > 0 {
		a.timers = append(a.timers, rc.goTimeout())
		if len(a.timers) <= 2 { // first mutant fails twice, second survives
			result = oFail
		}
	} else if len(only) == 0 {
		time.Sleep(68 * time.Second)
	} else {
		time.Sleep(3 * time.Second)
	}
	return runResult{Tests: map[string]tres{"fx::TestA": {O: result}}}, nil
}

func TestLineMutantSelectionTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &timedSelection{}
		r := &runner{
			rc:  &runCtx{opt: &options{noP2P: true, maxMutants: 2, timeout: 10 * time.Minute}},
			rep: &report{}, ads: []adapter{a},
			targets: []*target{{ad: a, key: "fx::TestA", unit: "fx", tr: &testReport{}}},
		}
		tr := &tree{dir: t.TempDir(), touched: map[string]bool{}, bl: &blobs{m: map[string][]byte{":m.go": nil}}}
		if err := r.execute(t.Context(), tr); err != nil {
			t.Fatal(err)
		}
		ms := []lineMutant{
			{File: "m.go", Content: []byte("package fx\nconst A = 1")},
			{File: "m.go", Content: []byte("package fx\nconst A = 2")},
		}
		tally, err := r.runLineMutants(t.Context(), tr, r.targets, ms)
		if err != nil {
			t.Fatal(err)
		}
		if tally.killed != 1 || tally.survived != 1 {
			t.Fatalf("killed %d, survived %d, want one of each", tally.killed, tally.survived)
		}
		// The survivor triggers a full-package baseline, which keeps the long timer.
		want := []time.Duration{12 * time.Second, 12 * time.Second, 12 * time.Second, 272 * time.Second}
		if !slices.Equal(a.timers, want) {
			t.Errorf("selected mutant and full recheck timers = %v, want %v", a.timers, want)
		}
	})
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
	t.Parallel()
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

// baseTestRunner is a runner over fixture f whose build-context query
// runs in f.dir with the test process's environment (minus any host
// GOFLAGS, so a case sets its own), the way the Go adapter's runs do.
func baseTestRunner(f *fixture, tags string) *runner {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GOFLAGS=") {
			env = append(env, e)
		}
	}
	rc := &runCtx{
		opt: &options{goTags: tags, timeout: time.Minute},
		wt:  f.dir,
		bl:  &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}},
		mb:  f.base,
		iso: &isolation{env: env, bins: map[string]string{}},
	}
	return &runner{rc: rc}
}

// Mutation: revert the MatchFile check in baseTestFuncs and this fails by
// assertion (FuzzX is present: a base test that does not build here names a
// PR-added test of the same name as pre-existing).
func TestBaseTestFuncsSkipsFilesThatDoNotBuildHere(t *testing.T) {
	other := "windows"
	if runtime.GOOS == "windows" {
		other = "linux"
	}
	f := newFixture(t, map[string]string{
		"go.mod":                      goMod,
		"pkg/other_test.go":           "//go:build " + other + "\n\npackage pkg\n\nimport \"testing\"\n\nfunc FuzzX(f *testing.F) {}\n",
		"pkg/this_test.go":            "package pkg\n\nimport \"testing\"\n\nfunc TestHere(t *testing.T) {}\n",
		"pkg/x_" + other + "_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestSuffixed(t *testing.T) {}\n",
	}, nil)
	r := baseTestRunner(f, "")
	got := r.baseTestFuncs(context.Background(), "pkg")
	if !got["TestHere"] {
		t.Errorf("baseTestFuncs = %v, want TestHere present", got)
	}
	if got["FuzzX"] {
		t.Errorf("baseTestFuncs = %v, want FuzzX absent: other_test.go does not build here", got)
	}
	if got["TestSuffixed"] {
		t.Errorf("baseTestFuncs = %v, want TestSuffixed absent: its _%s suffix does not build here", got, other)
	}
}

// Mutation: drop the go list build-context query (or the -tags flag from
// goBuildFlags) and the tagged case fails by assertion (TestTagged absent,
// TestDefault present).
func TestBaseTestFuncsHonoursGoTags(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":              goMod,
		"pkg/tagged_test.go":  "//go:build integration\n\npackage pkg\n\nimport \"testing\"\n\nfunc TestTagged(t *testing.T) {}\n",
		"pkg/default_test.go": "//go:build !integration\n\npackage pkg\n\nimport \"testing\"\n\nfunc TestDefault(t *testing.T) {}\n",
	}, nil)
	for _, tc := range []struct {
		tags         string
		present, not string
	}{
		{"", "TestDefault", "TestTagged"},
		{"integration", "TestTagged", "TestDefault"},
		{"other,integration", "TestTagged", "TestDefault"},
		// legacy space form: go keeps the comma in "other," so only integration is set
		{"other, integration", "TestTagged", "TestDefault"},
	} {
		r := baseTestRunner(f, tc.tags)
		got := r.baseTestFuncs(context.Background(), "pkg")
		if !got[tc.present] || got[tc.not] {
			t.Errorf("--go-tags %q: baseTestFuncs = %v, want %s present and %s absent", tc.tags, got, tc.present, tc.not)
		}
	}
}

// TestBaseTestFuncsMatchesGoList is the oracle for baseTestFuncs: on a
// fixture where base equals head, the test functions it selects must be
// exactly those of the files `go list -test` selects under the same
// --go-tags / GOFLAGS. Go's own selection is the expected set; nothing is
// hard-coded. Each fixture file defines one uniquely named test, so the
// function set reads the file selection back.
// Mutation: guessing the -tags split (or ignoring GOFLAGS) in
// baseTestFuncs makes the quoted and GOFLAGS cases fail by assertion.
func TestBaseTestFuncsMatchesGoList(t *testing.T) {
	other := "windows"
	for _, cand := range []string{"windows", "linux", "darwin", "freebsd"} {
		if cand != runtime.GOOS {
			other = cand
			break
		}
	}
	mk := func(constraint, fn string) string {
		s := "package pkg\n\nimport \"testing\"\n\nfunc " + fn + "(t *testing.T) {}\n"
		if constraint != "" {
			s = "//go:build " + constraint + "\n\n" + s
		}
		return s
	}
	funcOf := map[string]string{
		"a_test.go":               "TestA",
		"gc_test.go":              "TestGC",
		"gccgo_test.go":           "TestGCCGo",
		"i_test.go":               "TestI",
		"o_test.go":               "TestO",
		"ab_test.go":              "TestAB",
		"x_" + other + "_test.go": "TestOtherOS",
	}
	base := map[string]string{
		"go.mod":                      strings.Replace(goMod, "module fx", "module example.invalid/oracle", 1),
		"pkg/pkg.go":                  "package pkg\n",
		"pkg/a_test.go":               mk("", "TestA"),
		"pkg/documentation_test.go":   strings.Replace(mk("", "TestDocumentation"), "package pkg", "package documentation", 1),
		"pkg/gc_test.go":              mk("gc", "TestGC"),
		"pkg/gccgo_test.go":           mk("gccgo", "TestGCCGo"),
		"pkg/i_test.go":               mk("integration", "TestI"),
		"pkg/o_test.go":               mk("other && integration", "TestO"),
		"pkg/ab_test.go":              mk("a && b", "TestAB"),
		"pkg/x_" + other + "_test.go": mk("", "TestOtherOS"),
	}
	f := newFixture(t, base, nil)
	envFor := func(goflags string) []string {
		var env []string
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "GOFLAGS=") {
				env = append(env, e)
			}
		}
		if goflags != "" {
			env = append(env, "GOFLAGS="+goflags)
		}
		return env
	}
	for _, tc := range []struct {
		name    string
		tags    string
		goflags string
	}{
		{"empty", "", ""},
		{"integration", "integration", ""},
		{"other comma space", "other, integration", ""},
		{"quoted a b", "'a b'", ""},
		{"quoted elements", "'a' 'b'", ""},
		{"GOFLAGS", "", "-tags=integration"},
		{"GOFLAGS JSON", "", "-json"},
		{"GOFLAGS compiler", "", "-compiler=gccgo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := envFor(tc.goflags)
			args := []string{"list", "-json=false"}
			if tc.tags != "" {
				args = append(args, "-tags", tc.tags)
			}
			args = append(args, "-test", "-f", "{{join .TestGoFiles \",\"}}", "./pkg")
			cmd := exec.Command("go", args...)
			cmd.Dir = f.dir
			cmd.Env = env
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go %v: %v\n%s", args, err, stderr.String())
			}
			want := map[string]bool{}
			first := strings.TrimSpace(string(out)) // -test prints one line per package variant; all name the same files
			if i := strings.IndexByte(first, '\n'); i >= 0 {
				first = first[:i]
			}
			for _, file := range strings.Split(first, ",") {
				if file == "" {
					continue
				}
				fn, ok := funcOf[file]
				if !ok {
					t.Fatalf("oracle selected unexpected file %q (all: %s)", file, out)
				}
				want[fn] = true
			}
			rc := &runCtx{
				opt: &options{goTags: tc.tags, timeout: time.Minute},
				wt:  f.dir,
				bl:  &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}},
				mb:  f.base,
				iso: &isolation{env: env, bins: map[string]string{}},
			}
			got := (&runner{rc: rc}).baseTestFuncs(context.Background(), "pkg")
			var gs, ws []string
			for n := range got {
				gs = append(gs, n)
			}
			for n := range want {
				ws = append(ws, n)
			}
			slices.Sort(gs)
			slices.Sort(ws)
			if !slices.Equal(gs, ws) {
				t.Errorf("--go-tags %q GOFLAGS %q: baseTestFuncs files = %v, go list selects %v", tc.tags, tc.goflags, gs, ws)
			}
		})
	}
}

func TestBaseTestFuncsLeavesTestsUncreditedWhenGoListFails(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":        goMod,
		"pkg/a_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
	}, nil)
	r := baseTestRunner(f, "")
	r.rc.iso.bins["go"] = filepath.Join(f.dir, "missing-go")
	if got := r.baseTestFuncs(context.Background(), "pkg"); len(got) != 0 {
		t.Errorf("baseTestFuncs = %v after go list failed, want no eligible tests", got)
	}
}

func TestClassifyEquivalenceWordSize(t *testing.T) {
	src := []byte("package fx\nconst width = 32 << (^uint(0) >> 63)\nfunc F(x uint) uint {\n if x > width { return 64 }\n return x\n}\n")
	m := lineMutant{Line: 4, Column: 7, Op: "comparison/gt-to-ge", From: ">", To: ">="}
	for _, arch := range []string{"386", "amd64", "unknown"} {
		got, _ := classifyEquivalence(src, m, types.SizesFor("gc", arch))
		if (got == equivalenceProven) != (arch == "amd64") {
			t.Errorf("arch %s: got %q", arch, got)
		}
	}
}
