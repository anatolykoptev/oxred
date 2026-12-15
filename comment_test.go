// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"strings"
	"testing"
)

// goTestQuotedComment: a Go test file whose doc comment quotes code, as a
// `// Mutation:` note does. The comment is not an assertion.
const goTestQuotedComment = "package fx\n\nimport \"testing\"\n\n" +
	"// Mutation: in Abs, `if x < 0 {` is removed; t.Fatal fires on the result != 2.\n" +
	"// require.Equal(t, 2, Abs(-2)) is the check.\n" +
	"func TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"

// A file with CRLF line endings, an opaque suite method and, outside every
// test, a block comment that quotes an assertion on its interior line. The
// head edits that interior line.
const goCRLFBase = "package fx\r\n\r\nimport \"testing\"\r\n\r\n" +
	"/*\r\n * Mutation: if x != y {\r\n */\r\n" +
	"type suiteFx struct{}\r\n\r\nfunc (s *suiteFx) TestOld(t *testing.T) {\r\n\t_ = Abs(2)\r\n}\r\n"

// Comment-only text is never an assertion, whatever it quotes, in a file with
// CRLF line endings too: the extent of a comment is read from the source bytes.
// go/scanner drops the carriage returns from the comment text, so an end taken
// from the AST falls short of the real "*/" and a changed interior line would
// read as code.
// Mutation: take the end of a comment from c.End() in goCode (adapter_go.go)
// and this fails by assertion (UNSUPPORTED instead of RED).
func TestCRLFBlockCommentInteriorIsNotAnAssertion(t *testing.T) {
	head := strings.Replace(goCRLFBase, "if x != y {", "if a != b {", 1)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": goCRLFBase},
		map[string]string{"m.go": absFix, "old_test.go": head, "new_test.go": goTestAbs})
	r := f.run("--no-history")
	expect(t, r, "RED", map[string]string{"TestAbsNegative": vRed})
	if hasFinding(r, "unidentified_test", "") {
		t.Errorf("a comment line was reported as an assertion: %+v", r.Findings)
	}
}

// goCode blanks every comment byte, newlines kept, from the comment's physical
// extent: a comment opened after code or closed before code leaves the code
// beside it, a CRLF file loses the whole comment.
// Mutation: make goCode return the source lines unchanged and this fails by
// assertion.
func TestGoCodeMasksComments(t *testing.T) {
	assert := patterns["go"].assert
	for _, c := range []struct {
		name  string
		src   string
		line  int // 1-based line to look at
		match bool
	}{
		{"block opened after code, CRLF", "package fx\r\n\r\nvar x = 1 /* a\r\n if a != b {\r\n */\r\n", 4, false},
		{"block closed before code", "package fx\n\nfunc h() {\n\t/* c */ if a != b {\n\t}\n}\n", 4, true},
		// 16 CRLF line breaks inside the comment: go/scanner drops their carriage
		// returns from the comment text, so an end taken from c.End() stops 16
		// bytes short and would leave the closing line's code-like text behind
		{"long CRLF block comment", "package fx\r\n\r\n/*" + strings.Repeat("\r\n x", 16) + "\r\n if a != b {*/\r\n", 20, false},
		{"line comment", "package fx\n\n// if a != b {\nvar x = 1\n", 3, false},
		{"line comment, CRLF", "package fx\r\n\r\n// if a != b {\r\nvar x = 1\r\n", 3, false},
		{"trailing comment after code", "package fx\n\nfunc h() {\n\tif a != b { // if c != d {\n\t}\n}\n", 4, true},
		{"slashes inside a string", "package fx\n\nvar s = \"// if a != b {\"\n", 3, false},
		{"raw string with a comment opener", "package fx\n\nvar s = `/* if a != b {\n*/`\n", 3, false},
		{"opener in a comment", "package fx\n\n/* /* if a != b {\n*/\nvar x = 1\n", 3, false},
	} {
		p, err := goAdapter{}.parse(context.Background(), nil, "x_test.go", []byte(c.src))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.line > len(p.Code) {
			t.Fatalf("%s: %d code lines, want line %d", c.name, len(p.Code), c.line)
		}
		if got := assert.MatchString(p.Code[c.line-1]); got != c.match {
			t.Errorf("%s: line %d %q matches=%v, want %v", c.name, c.line, p.Code[c.line-1], got, c.match)
		}
		if n := strings.Count(c.src, "\n"); len(p.Code) != n+1 {
			t.Errorf("%s: %d code lines for %d line feeds", c.name, len(p.Code), n)
		}
	}
}

// A string literal is not code either: assertion-shaped text inside one,
// interpreted or raw, is blanked, while code beside a string on the same
// line still counts.
// Mutation: make goStringRanges return nil (or drop it from the mask call
// in goAdapter.parse) and this fails by assertion.
func TestGoCodeMasksStrings(t *testing.T) {
	assert := patterns["go"].assert
	for _, c := range []struct {
		name  string
		src   string
		line  int // 1-based line to look at
		match bool
	}{
		{"interpreted string", "package fx\n\nvar c = T{src: \"if a != b {\"}\n", 3, false},
		{"raw string, second row", "package fx\n\nvar s = `first\nrequire.Equal(t, a, b)\nlast`\n", 4, false},
		{"code beside a string holding slashes", "package fx\n\nfunc h() {\n\tx := \"//\"; if a != b {\n\t}\n}\n", 4, true},
		{"t.Fatal inside a string", "package fx\n\nvar s = \"t.Fatal(x)\"\n", 3, false},
	} {
		p, err := goAdapter{}.parse(context.Background(), nil, "x_test.go", []byte(c.src))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.line > len(p.Code) {
			t.Fatalf("%s: %d code lines, want line %d", c.name, len(p.Code), c.line)
		}
		if got := assert.MatchString(p.Code[c.line-1]); got != c.match {
			t.Errorf("%s: line %d %q matches=%v, want %v", c.name, c.line, p.Code[c.line-1], got, c.match)
		}
		if n := strings.Count(c.src, "\n"); len(p.Code) != n+1 {
			t.Errorf("%s: %d code lines for %d line feeds", c.name, len(p.Code), n)
		}
	}
}

// The quotes of a masked string literal stay, so the line still reads as code.
// Mutation: mask the whole range in srcmap.go mask (drop the lo+1, hi-1 step)
// and the quotes turn to spaces: this fails by assertion.
func TestMaskedGoStringKeepsItsQuotes(t *testing.T) {
	src := "package fx\n\nvar a = \"t.Fatal(x)\"\nvar b = `raw\nrow`\nvar c = \"\"\n"
	p, err := goAdapter{}.parse(context.Background(), nil, "x_test.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"package fx", "", "var a = \"          \"", "var b = `   ", "   `", "var c = \"\"", ""}
	if len(p.Code) != len(want) {
		t.Fatalf("code = %q, want %q", p.Code, want)
	}
	for i := range want {
		if p.Code[i] != want[i] {
			t.Errorf("row %d = %q, want %q", i+1, p.Code[i], want[i])
		}
	}
}

// A Go test whose doc comment quotes code must not read as an assertion
// outside every test.
// Mutation: match p.assert against the raw diff line in changedOutsideTests
// (identify.go) and this fails by assertion (UNSUPPORTED instead of RED).
func TestCommentQuotingCodeIsNotAnUnidentifiedAssertion(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy},
		map[string]string{"m.go": absFix, "m_test.go": goTestQuotedComment})
	r, rec := runRec(t, f)
	expect(t, r, "RED", map[string]string{"TestAbsNegative": vRed})
	if hasFinding(r, "unidentified_test", "") {
		t.Errorf("a comment line was reported as an assertion: %+v", r.Findings)
	}
	if rec.ReasonClass != "" || rec.Reason != "" {
		t.Errorf("a RED run records no reason: %+v", rec)
	}
}

// Code on the same line as a comment still counts: the inline comment is
// blanked, the assertion beside it is not.
// Mutation: blank whole lines that hold a comment and this fails by assertion.
func TestInlineCommentBesideAssertionStillCounts(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\t/*\n\tnote\n\t*/\n\tx := Abs(2)\n\t_ = x\n}\n"
	headQuoted := strings.Replace(base, "\tnote\n", "\tif x != y {\n", 1)
	headInline := strings.Replace(base, "\t_ = x\n", "\t/* c */ if x != 2 { t.Fatal(\"x\") }\n", 1)
	run := func(head string) *report {
		f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
			map[string]string{"m.go": absFix, "old_test.go": head, "new_test.go": goTestAbs})
		return f.run("--no-history")
	}
	if r := run(headQuoted); r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("block comment interior: verdict %s %+v", r.Verdict, r.Findings)
	}
	if r := run(headInline); r.Verdict != "UNSUPPORTED" {
		t.Errorf("code after an inline comment: verdict %s %+v", r.Verdict, r.Findings)
	}
}

// Assertion-shaped text inside a string literal in a testify-style suite
// method is not an assertion outside every test: a changed interpreted
// string, then a raw string spanning three rows quoting require.Equal,
// both leave the run to end RED, while real code on that line still ends
// it UNSUPPORTED.
// Mutation: make goStringRanges return nil (or drop it from the mask call
// in goAdapter.parse) and this fails by assertion (UNSUPPORTED instead of RED).
func TestStringLiteralOutsideATestIsNotAnAssertion(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\t_ = \"if x != y {\"\n}\n"
	headInterpreted := strings.Replace(base, "_ = \"if x != y {\"", "_ = \"if a != b {\"", 1)
	headRaw := strings.Replace(base, "\t_ = \"if x != y {\"\n", "\t_ = `first\nrequire.Equal(t, a, b)\nlast`\n", 1)
	headCode := strings.Replace(base, "\t_ = \"if x != y {\"\n", "\tif x != 2 { t.Fatal(\"x\") }\n", 1)
	run := func(head string) *report {
		f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
			map[string]string{"m.go": absFix, "old_test.go": head, "new_test.go": goTestAbs})
		return f.run("--no-history")
	}
	if r := run(headInterpreted); r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("interpreted string: verdict %s %+v", r.Verdict, r.Findings)
	}
	if r := run(headRaw); r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("raw string: verdict %s %+v", r.Verdict, r.Findings)
	}
	if r := run(headCode); r.Verdict != "UNSUPPORTED" {
		t.Errorf("real code: verdict %s %+v", r.Verdict, r.Findings)
	}
}

// An assertion changed inside a testify-style suite method is known from the
// diff alone: the run stops before any test runs, names the shape, and says
// UNSUPPORTED even though a new test fails at head (which a full run would
// have reported as HEAD_FAILS).
// Mutation: delete the early-exit branch in run (core.go) and this fails by
// assertion (HEAD_FAILS, tests ran).
func TestStaticUnidentifiedFailsFastNamingTheShape(t *testing.T) {
	base := "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	head := strings.Replace(base, "Abs(2) != 2", "Abs(3) != 3", 1)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "old_test.go": base},
		map[string]string{
			"m.go":        goAbsBuggy + "\nfunc Neg(x int) int { return x }\n",
			"old_test.go": head,
			"new_test.go": goTestAbs,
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
	if rec.ReasonClass != classToolUnsupported || !strings.Contains(string(rec.Reason), "suite method") {
		t.Errorf("record %+v", rec)
	}
}

// A Fuzz function whose assertion the diff adds: known from the diff, so the
// run stops before any test runs and the reason names the shape.
// Mutation: drop the Opaque span in goAdapter.parse and the shape is missing.
func TestUnidentifiedGoFuzzAssertionFailsFast(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      absFix,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n\nfunc FuzzAbs(f *testing.F) {\n\tf.Add(-3)\n\tf.Fuzz(func(t *testing.T, x int) {\n\t\tif Abs(x) < 0 && x != -x {\n\t\t\tt.Fatal(\"neg\")\n\t\t}\n\t})\n}\n",
	})
	r := f.run()
	if r.Verdict != "UNSUPPORTED" || !strings.Contains(r.Reason, "fuzz test") || len(r.Runs) != 0 {
		t.Errorf("verdict %s reason %q runs %d, want UNSUPPORTED naming the fuzz test before any run", r.Verdict, r.Reason, len(r.Runs))
	}
}

// A vitest docblock that quotes an assertion, edited outside every test, is a
// comment: the TypeScript scanner places it, so the run goes on and ends RED.
// A regex literal or a string holding "//" is not a comment.
// Mutation: stop blanking comments in tsparse.cjs (return the source as is)
// and this fails by assertion (UNSUPPORTED).
func TestTSDocblockQuotingAssertionIsNotAnUnidentifiedAssertion(t *testing.T) {
	nm := nodeModules(t)
	pkg := "{\"type\":\"module\"}\n"
	base := "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\n/**\n * Checks abs.\n * expect(x).toBe(y)\n */\nconst re = /\\/\\/ not a comment/\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n"
	head := strings.Replace(base, "expect(x).toBe(y)", "expect(a).toBe(b)", 1)
	f := newFixture(t, map[string]string{
		"package.json": pkg, ".gitignore": "node_modules\n",
		"src/m.ts":      "export function abs(x: number): number {\n  return x\n}\n",
		"src/m.test.ts": base,
	}, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": head,
		"src/n.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of two', () => {\n  expect(abs(-3)).toBe(3)\n})\n",
	})
	r := f.run("--link", "node_modules="+nm, "--no-history")
	expect(t, r, "RED", map[string]string{"abs of two": vRed})
	if hasFinding(r, "unidentified_test", "") {
		t.Errorf("a docblock line was reported as an assertion: %+v", r.Findings)
	}
}

// The same for Python: a `#` comment that quotes an assertion is a comment, an
// assertion with a trailing comment is not.
// Mutation: stop blanking comments in pyparse.py and this fails by assertion.
func TestPyCommentQuotingAssertionIsNotAnUnidentifiedAssertion(t *testing.T) {
	py := pyPython(t)
	base := "import unittest\nfrom lib import f\n\n# self.assertEqual(f(1), 1)\nclass AbsCase(unittest.TestCase):\n    def test_old(self):\n        pass\n\ndef test_abs():\n    assert f(-2) == 2\n"
	newTest := "\ndef test_new():\n    assert f(-3) == 3\n"
	head := strings.Replace(base, "# self.assertEqual(f(1), 1)", "# self.assertEqual(f(2), 2)", 1) + newTest
	mk := func(h string) *report {
		f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/test_lib.py": base},
			map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/test_lib.py": h})
		return f.run("--python", py, "--no-history")
	}
	if r := mk(head); r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("a comment line was reported as an assertion: %s %+v", r.Verdict, r.Findings)
	}
	inline := strings.Replace(base, "        pass\n", "        self.assertEqual(f(1), 1)  # ok\n", 1) + newTest
	if r := mk(inline); r.Verdict != "UNSUPPORTED" {
		t.Errorf("an assertion with a trailing comment: %s %+v", r.Verdict, r.Findings)
	}
}

// A Python file with a lone carriage return (a line break to Python, none to
// git) keeps git's rows: the edited assertion in a TestCase method is reported
// at git's line 6, not at the row Python's own counter gives it.
// Mutation: split rows in pyparse.py at (\r\n|\n) only, not at a lone "\r",
// and this fails by assertion.
func TestPyLoneCarriageReturnKeepsGitLineNumbers(t *testing.T) {
	py := pyPython(t)
	base := "import unittest\nfrom lib import f\n# c1\r# c2\nclass AbsCase(unittest.TestCase):\n    def test_old(self):\n        self.assertEqual(f(1), 1)\n"
	head := strings.Replace(base, "f(1), 1", "f(2), 2", 1) + "\ndef test_new():\n    assert f(-3) == 3\n"
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/test_lib.py": base},
		map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/test_lib.py": head})
	r := f.run("--python", py, "--no-history")
	if r.Verdict != "UNSUPPORTED" || len(r.Findings) != 1 || r.Findings[0].Line != 6 {
		t.Errorf("verdict %s %+v, want the edited TestCase assertion reported at git's line 6", r.Verdict, r.Findings)
	}
}

// A comment that quotes an assertion is a comment in a Python file with a lone
// carriage return too: the masked text keeps git's rows, so the comment on
// git's row 3 is blanked and nothing is reported.
// Mutation: make source.mask refuse every range (srcmap.go) and this fails by
// assertion (UNSUPPORTED from the raw diff line).
func TestPyLoneCRCommentQuotingAssertionIsNotAnAssertion(t *testing.T) {
	py := pyPython(t)
	base := "import unittest\nfrom lib import f\n# c1\r# self.assertEqual(f(1), 1)\nclass AbsCase(unittest.TestCase):\n    def test_old(self):\n        pass\n"
	head := strings.Replace(base, "f(1), 1", "f(2), 2", 1) + "\ndef test_new():\n    assert f(-3) == 3\n"
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/test_lib.py": base},
		map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/test_lib.py": head})
	r := f.run("--python", py, "--no-history")
	if r.Verdict != "RED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("verdict %s %+v, want RED: the comment is not an assertion", r.Verdict, r.Findings)
	}
}

// A lone carriage return above a helper must not move the helper's extent: a
// module-level assertion edited on the next row stays outside it and is
// reported at git's row. Python's and TypeScript's own counters both count the
// lone carriage return, so a row taken from them shifts the helper over the
// assertion and hides the finding.
// Mutation: publish a script's row again (scripts report line numbers, or
// source.row counts a lone "\r") and this fails by assertion (no finding).
func TestLoneCRAboveHelperDoesNotHideAnAssertion(t *testing.T) {
	t.Run("python", func(t *testing.T) {
		py := pyPython(t)
		base := "import unittest\n# a\r# b\ndef check(x):\n    return x\nassert check(1) == 1\n"
		head := strings.Replace(base, "== 1", ">= 1", 1) + "\ndef test_new():\n    assert check(2) == 2\n"
		f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/helpers_test.py": base},
			map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/helpers_test.py": head})
		r := f.run("--python", py, "--no-history")
		if r.Verdict != "UNSUPPORTED" || len(r.Findings) != 1 || r.Findings[0].Line != 5 {
			t.Errorf("verdict %s %+v, want the edited module-level assertion reported at git's row 5", r.Verdict, r.Findings)
		}
	})
	t.Run("typescript", func(t *testing.T) {
		nm := nodeModules(t)
		base := "import { expect, it } from 'vitest'\n// a\r// b\nfunction check(x: number) { return x }\nexpect(check(1)).toBe(1)\n"
		head := strings.Replace(base, ".toBe(1)", ".toBeGreaterThan(0)", 1) + "\nit('new', () => {\n  expect(check(2)).toBe(2)\n})\n"
		f := newFixture(t, map[string]string{"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n", "src/m.ts": "export const x = 1\n", "src/m.test.ts": base},
			map[string]string{"src/m.ts": "export const x = 2\n", "src/m.test.ts": head})
		r := f.run("--link", "node_modules="+nm, "--no-history")
		if r.Verdict != "UNSUPPORTED" || len(r.Findings) != 1 || r.Findings[0].Line != 4 {
			t.Errorf("verdict %s %+v, want the edited module-level assertion reported at git's row 4", r.Verdict, r.Findings)
		}
	})
}

// --no-p2p skips the merge-base run, not the early exit: a changed assertion
// no test owns still ends the run as UNSUPPORTED before any test runs, and the
// count in the reason is the count of findings.
// Mutation: skip the early exit under --no-p2p again (core.go) and this fails
// by assertion (the run goes on to its end).
func TestNoP2PStillStopsOnAStaticUnidentified(t *testing.T) {
	suite := func(arg string) string {
		return "package fx\n\nimport \"testing\"\n\ntype suiteFx struct{}\n\nfunc (s *suiteFx) TestOld(t *testing.T) {\n\tif Abs(" + arg + ") != " + arg + " {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n"
	}
	other := strings.Replace(suite("2"), "suiteFx", "otherFx", -1)
	f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": goAbsBuggy, "a_test.go": suite("2"), "b_test.go": other},
		map[string]string{
			"m.go":      absFix,
			"a_test.go": suite("3"), "b_test.go": strings.Replace(other, "Abs(2) != 2", "Abs(4) != 4", 1),
			"new_test.go": goTestAbs,
		})
	r := f.run("--no-p2p", "--no-history")
	n := 0
	for _, fi := range r.Findings {
		if fi.Detector == "unidentified_test" {
			n++
		}
	}
	if r.Verdict != "UNSUPPORTED" || !strings.Contains(r.Reason, "no test was run") || n != 2 || !strings.Contains(r.Reason, "(2 unidentified)") || len(r.Runs) != 0 {
		t.Errorf("verdict %s reason %q with %d findings, runs %d, want UNSUPPORTED from the early exit counting 2", r.Verdict, r.Reason, n, len(r.Runs))
	}
}

// A helper's extent is a byte range of the file, turned into rows once, by
// line feeds: with CRLF line endings a helper with an edited assertion keeps
// its extent, and the assertion is not read as an unidentified one.
// Mutation: stop appending the helper extents to p.Spans (scriptOut.parsed,
// adapter_script.go) and this fails by assertion (UNSUPPORTED).
func TestPyCRLFHelperKeepsItsSpan(t *testing.T) {
	py := pyPython(t)
	base := "def check(x):\r\n    assert x == 0\r\n"
	head := "def check(x):\r\n    assert x == 1\r\n\r\ndef test_new():\r\n    check(1)\r\n"
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/helpers_test.py": base},
		map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/helpers_test.py": head})
	r := f.run("--python", py, "--no-history")
	if r.Verdict == "UNSUPPORTED" || hasFinding(r, "unidentified_test", "") {
		t.Errorf("verdict %s %+v, want the helper's assertion owned by its span", r.Verdict, r.Findings)
	}
}

// A lone CR puts a helper on the same git row as a module-level assertion, but the helper owns only its own bytes.
func TestLoneCRBesideHelperDoesNotHideAnAssertion(t *testing.T) {
	py := pyPython(t)
	base := "import lib\n\nVALUE = 1\nassert VALUE >= 1\rhelper = 0\n"
	head := "import lib\n\nVALUE = 1\nassert VALUE == 1\rhelper = 0\n\ndef test_new():\n    assert lib.f(-3) == 3\n"
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n", "tests/test_h.py": base},
		map[string]string{"lib.py": "def f(x):\n    return abs(x)\n", "tests/test_h.py": head})
	r := f.run("--python", py, "--no-history")
	if r.Verdict != "UNSUPPORTED" || !hasFinding(r, "unidentified_test", "") {
		t.Errorf("verdict %s %+v, want UNSUPPORTED with an unidentified_test finding", r.Verdict, r.Findings)
	}
}

// A second assertion on the same row, after a helper that holds the first,
// is outside the helper even though the row starts inside it: every match
// on a changed row is judged, not only the first.
// Mutation: judge only the first match (FindStringIndex on both the h.New
// and h.Old loops in identify.go) and this fails by assertion (the helper's
// expect hides the module-level one).
func TestTSAssertionAfterAHelperOnOneRow(t *testing.T) {
	nm := nodeModules(t)
	base := "import { expect, it } from 'vitest'\nfunction check() { expect(1).toBe(1) } expect(check()).toBe(undefined)\n"
	head := strings.Replace(base, ".toBe(undefined)", ".toBeUndefined()", 1) + "it('new', () => {\n  expect(check()).toBeUndefined()\n})\n"
	f := newFixture(t, map[string]string{"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n", "src/m.ts": "export const x = 1\n", "src/m.test.ts": base},
		map[string]string{"src/m.ts": "export const x = 2\n", "src/m.test.ts": head})
	r := f.run("--link", "node_modules="+nm, "--no-history")
	if r.Verdict != "UNSUPPORTED" || !hasFinding(r, "unidentified_test", "") {
		t.Errorf("verdict %s %+v, want UNSUPPORTED with an unidentified_test finding", r.Verdict, r.Findings)
	}
}

// Assertion-shaped text inside a TypeScript string, regular expression or
// template literal is not code on a changed row of either side of the diff: a
// literal row must leave the run RED, not stop it as unidentified. A real call
// inside a template substitution is still code, and a helper before the
// literal keeps its byte extent, so the substitution is still reported.
// Mutation: drop the literal ranges from the mask (scripts/tsparse.cjs or
// adapter_script.go) and the added and deleted literal cases fail by assertion
// (UNSUPPORTED instead of RED); mask the whole template expression and the
// substitution case fails by assertion (RED instead of UNSUPPORTED).
func TestTSLiteralTextOutsideATestIsNotAnAssertion(t *testing.T) {
	nm := nodeModules(t)
	const (
		pkg      = "{\"type\":\"module\"}\n"
		header   = "import { expect, it } from 'vitest'\nimport { x } from './m'\n\n"
		newTest  = header + "it('new', () => {\n  expect(x).toBe(2)\n})\n"
		helper   = "const label = \"new\"; "
		plain    = "console.log(\"ok\")\n"
		quoted   = "console.log(\"expect(value)\")\n"
		template = "console.log(`expect(value)`)\n"
		regex    = "console.log(/expect(value)/)\n"
		subst    = "console.log(`${expect(value)}`)\n"
	)
	run := func(oldRow, newRow string) *report {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/m.ts":      "export const x = 1\n",
			"src/m.test.ts": header + oldRow,
		}, map[string]string{
			"src/m.ts":      "export const x = 2\n",
			"src/m.test.ts": header + newRow,
			"src/n.test.ts": newTest,
		})
		return f.run("--link", "node_modules="+nm, "--no-history")
	}
	for _, c := range []struct {
		name, oldRow, newRow string
		want                 string
	}{
		{"added string literal", helper + plain, helper + quoted, "RED"},
		{"deleted string literal", helper + quoted, helper + plain, "RED"},
		{"added template literal", helper + plain, helper + template, "RED"},
		{"deleted template literal", helper + template, helper + plain, "RED"},
		{"added regular expression literal", helper + plain, helper + regex, "RED"},
		{"template substitution is code", helper + plain, helper + subst, "UNSUPPORTED"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := run(c.oldRow, c.newRow)
			if c.want == "RED" {
				expect(t, r, "RED", map[string]string{"new": vRed})
				if hasFinding(r, "unidentified_test", "") {
					t.Errorf("literal text was reported as an assertion: %+v", r.Findings)
				}
				return
			}
			if r.Verdict != "UNSUPPORTED" || !hasFinding(r, "unidentified_test", "") {
				t.Errorf("verdict %s %+v, want UNSUPPORTED with an unidentified_test finding", r.Verdict, r.Findings)
			}
		})
	}
}
