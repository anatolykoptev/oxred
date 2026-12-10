// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptRC is a run context that can run the embedded parse scripts: the
// pinned python and a node_modules with typescript, both from ./selftest.sh.
func scriptRC(t *testing.T) *runCtx {
	t.Helper()
	py, nm := pyPython(t), nodeModules(t)
	out := t.TempDir()
	return &runCtx{
		opt: &options{timeout: time.Minute, jsRoot: "."},
		wt:  filepath.Dir(nm), out: out,
		iso: &isolation{tmp: out, env: os.Environ(), bins: map[string]string{"python3": py}},
	}
}

// lineStyles: how a fixture's rows are broken. A parser's own line counter
// agrees with git's only for the first; the others are what the contract is
// for. "lone" puts a carriage return that git does not count, above every
// declaration the check looks at; "bom" adds a leading byte order mark.
var lineStyles = []string{"lf", "crlf", "lone", "bom"}

func styled(style string, rows ...string) string {
	switch style {
	case "crlf":
		return strings.Join(rows, "\r\n") + "\r\n"
	case "bom":
		return "\xef\xbb\xbf" + strings.Join(rows, "\n") + "\n"
	}
	return strings.Join(rows, "\n") + "\n"
}

// loneCR breaks the row in two for a parser that counts a lone carriage return
// as a line break, and not for git.
func loneCR(style, a, b string) string {
	if style == "lone" {
		return a + "\r" + b
	}
	return a + " " + b
}

// checkPositions is the contract of every adapter's parse: every row it
// publishes is git's, that is a row of the blob split at line feeds only. The
// declaration's name is on the row its extent starts at, the comment-masked
// text has one row per row of the file, and each of its rows is as long as the
// file's own row (so a column found in one is a column of the other).
func checkPositions(t *testing.T, label string, blob string, p parsed, names ...string) {
	t.Helper()
	rows := strings.Split(blob, "\n")
	last := func(name string) string {
		for _, sep := range []string{" > ", "::", "."} {
			if i := strings.LastIndex(name, sep); i >= 0 {
				name = name[i+len(sep):]
			}
		}
		return name
	}
	seen := map[string]bool{}
	check := func(kind, name string, start, end int) {
		seen[last(name)] = true
		if start < 1 || end < start || end > len(rows) {
			t.Errorf("%s: %s %q has rows %d..%d of %d", label, kind, name, start, end, len(rows))
			return
		}
		if !strings.Contains(rows[start-1], last(name)) {
			t.Errorf("%s: %s %q starts at row %d, %q: its name is not there", label, kind, name, start, rows[start-1])
		}
	}
	for _, d := range p.Tests {
		check("test", d.Name, d.Start, d.End)
	}
	for _, d := range p.Spans {
		check("helper", d.Name, d.Start, d.End)
	}
	for _, d := range p.Opaque {
		check("opaque", d.Name, d.Start, d.End)
	}
	for _, n := range names {
		if !seen[n] {
			t.Errorf("%s: %q is not among the published extents %v", label, n, seen)
		}
	}
	if len(p.Code) != len(rows) {
		t.Fatalf("%s: %d masked rows for %d rows of the file (comment masking unavailable?)", label, len(p.Code), len(rows))
	}
	for i, r := range p.Code {
		if len(r) != len(rows[i]) {
			t.Errorf("%s: masked row %d is %d bytes, the file's row is %d", label, i+1, len(r), len(rows[i]))
		}
	}
	for _, w := range []string{"comment", "quoted", "lone"} {
		if strings.Contains(strings.Join(p.Code, "\n"), w) {
			t.Errorf("%s: comment text %q survives in the masked code", label, w)
		}
	}
}

// Every adapter publishes rows as git counts them, whatever the file's line
// breaks: LF, CRLF, a lone carriage return a parser counts and git does not,
// and a leading byte order mark; and for TypeScript U+2028 and a non-BMP
// character inside a string.
// Mutation: count rows in source.row by anything but line feeds (srcmap.go:
// newSource without SetLinesForContent), or read a row from a script again
// (pyparse.py: print lineno) and this fails by assertion.
func TestAdaptersPublishGitRows(t *testing.T) {
	rc := scriptRC(t)
	ctx := context.Background()
	for _, style := range lineStyles {
		goSrc := styled(style,
			"package fx",
			"",
			"import \"testing\"",
			loneCR(style, "// é comment", "above"),
			"type suiteFx struct{}",
			"var raw = `a"+map[bool]string{true: "\r", false: " "}[style == "lone"]+"b`",
			"func helper() int { return 1 }",
			"func (s *suiteFx) TestOld(t *testing.T) { _ = helper() }",
			"func TestA(t *testing.T) { _ = helper() }",
			"func FuzzF(f *testing.F) {}",
		)
		p, err := goAdapter{}.parse(ctx, rc, "a_test.go", []byte(goSrc))
		if err != nil {
			t.Fatalf("go/%s: %v", style, err)
		}
		checkPositions(t, "go/"+style, goSrc, p, "TestA", "helper", "suiteFx", "raw", "TestOld", "FuzzF")

		pySrc := styled(style,
			"import unittest",
			loneCR(style, "# é lone comment", "# above"),
			"S = \"é\"  # ü comment",
			"def helper():",
			"    return 1",
			"CONST = 2",
			"def test_a():",
			"    assert helper() == 1  # comment",
			"class TestK:",
			"    def test_m(self):",
			"        pass",
			"    def aux(self):",
			"        pass",
		)
		p, err = pytestAdapter{}.parse(ctx, rc, "test_a.py", []byte(pySrc))
		if err != nil {
			t.Fatalf("pytest/%s: %v", style, err)
		}
		checkPositions(t, "pytest/"+style, pySrc, p, "test_a", "test_m", "helper", "CONST", "aux")

		tsSrc := styled(style,
			loneCR(style, "// é comment", "// above"),
			"import { expect, it, describe } from 'vitest'",
			"const s = 'a\u2028b😀c' // quoted comment",
			"function helper() { return 1 }",
			"const K = 2",
			"/* block comment",
			" * quoted */",
			"it('first', () => { expect(helper()).toBe(1) })",
			"describe('suite', () => {",
			"  it('inner', () => { expect(K).toBe(2) })",
			"})",
		)
		p, err = vitestAdapter{}.parse(ctx, rc, "a.test.ts", []byte(tsSrc))
		if err != nil {
			t.Fatalf("vitest/%s: %v", style, err)
		}
		checkPositions(t, "vitest/"+style, tsSrc, p, "first", "inner", "helper", "K", "s")
	}
}

// A comment range a script reports that the file does not confirm (outside the
// file, or not opening with the language's comment opener) makes the whole
// masked text unavailable: the caller then reads raw diff lines, which fails
// loud, never a shifted row.
// Mutation: skip the opener check in source.mask (srcmap.go) and this fails by
// assertion.
func TestMaskRefusesRangesTheFileDoesNotConfirm(t *testing.T) {
	src := newSource([]byte("x = 1  # c\ny = 2\n"))
	if rows, ok := src.mask([][2]int{{7, 10}}, opensHashComment); !ok || rows[0] != "x = 1"+strings.Repeat(" ", 5) {
		t.Fatalf("a real comment: ok %v rows %q", ok, rows)
	}
	for name, r := range map[string][2]int{"opens on code": {0, 5}, "past the end": {7, 99}, "empty": {7, 7}, "negative": {-1, 3}} {
		if rows, ok := src.mask([][2]int{r}, opensHashComment); ok {
			t.Errorf("%s: accepted, rows %q", name, rows)
		}
	}
}
