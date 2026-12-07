// SPDX-License-Identifier: Apache-2.0

package main

// Coverage of the change: the profile parsers and the changed-line
// arithmetic (pure), and the end-to-end Go fixtures. The Vitest and pytest
// run paths have no fixture runner here; their parsers are covered by the
// pure tests above the e2e ones.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// the real profile of an 11-line Sign function whose test runs only the
// negative branch; an end column of 1 means "ends at the start of that
// line", so 5.3,6.1 covers line 5 only.
const signProfile = `mode: set
fx/m.go:4.2,4.11 1 1
fx/m.go:5.3,6.1 1 1
fx/m.go:7.2,7.11 1 0
fx/m.go:8.3,9.1 1 0
fx/m.go:10.2,10.10 1 0
`

// renderCoverage assembles the report runner.coverage builds from the
// numbers and renders it through writeHuman — the production text contract
// of the step (docs/cli.md). writeHuman is a changed declaration of the
// step: with the step reverted the text report carries no coverage lines,
// so every coverage test below fails without the fix and passes with it.
func renderCoverage(t *testing.T, covered, total int, unc map[string][]int) string {
	t.Helper()
	var un []uncoveredFile
	for _, f := range sortedFiles(unc) {
		un = append(un, uncoveredFile{File: f, Lines: unc[f]})
	}
	var buf strings.Builder
	writeHuman(&buf, &report{Coverage: &coverageReport{Supported: true, Covered: covered, Total: total}, Uncovered: un})
	return buf.String()
}

// reportNumbers folds one file's executable-line map into the numbers
// runner.coverage reports for it: covered, total, uncovered ascending.
func reportNumbers(lines map[int]bool) (int, int, []int) {
	covered, total := 0, 0
	var un []int
	for l, hit := range lines {
		total++
		if hit {
			covered++
		} else {
			un = append(un, l)
		}
	}
	sort.Ints(un)
	return covered, total, un
}

func wantText(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("text report missing %q:\n%s", w, text)
		}
	}
}

func TestParseGoCover(t *testing.T) {
	got, err := parseGoCover([]byte(signProfile))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"fx/m.go": {4: true, 5: true, 7: false, 8: false, 10: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("profile = %v, want %v", got, want)
	}
	// two blocks on one line, one never run: the line is uncovered
	two, err := parseGoCover([]byte("mode: set\nfx/a.go:3.2,3.9 1 1\nfx/a.go:3.10,3.20 1 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(two, map[string]map[int]bool{"fx/a.go": {3: false}}) {
		t.Errorf("two blocks = %v, want {fx/a.go: {3: false}}", two)
	}
	// atomic mode accumulates counts; a count of 7 is covered
	atomic, err := parseGoCover([]byte("mode: atomic\nfx/a.go:3.2,3.9 1 7\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(atomic, map[string]map[int]bool{"fx/a.go": {3: true}}) {
		t.Errorf("atomic = %v, want {fx/a.go: {3: true}}", atomic)
	}
	// the parsed profile feeds the report, and the report renders through
	// writeHuman: 2 of 5 run, 7, 8 and 10 not (the profile's own numbers).
	covered, total, un := reportNumbers(got["fx/m.go"])
	wantText(t, renderCoverage(t, covered, total, map[string][]int{"fx/m.go": un}),
		"coverage: 2 of 5 changed production lines run by the diff-derived tests",
		"uncovered fx/m.go: lines 7-8, 10")
}

func TestChangedLineCoverage(t *testing.T) {
	cov, err := parseGoCover([]byte(signProfile))
	if err != nil {
		t.Fatal(err)
	}
	mapped := map[string]map[int]bool{"m.go": cov["fx/m.go"]} // the fx/ prefix mapped to the repo-relative path
	changed := map[string]map[int]bool{"m.go": {3: true, 4: true, 5: true, 6: true, 7: true, 8: true, 9: true, 10: true, 11: true}}
	covered, total, unc := changedLineCoverage(changed, mapped)
	if covered != 2 || total != 5 {
		t.Errorf("covered %d of %d, want 2 of 5", covered, total)
	}
	if !reflect.DeepEqual(unc, map[string][]int{"m.go": {7, 8, 10}}) {
		t.Errorf("uncovered %v, want {m.go: [7 8 10]}", unc)
	}
	// line 3 is changed but has no coverage entry: it counts nowhere (the
	// totals above already show it: 5 executable of 9 changed lines)
	if got := lineRanges([]int{7, 8, 10}); got != "7-8, 10" {
		t.Errorf("lineRanges = %q, want %q", got, "7-8, 10")
	}
	wantText(t, renderCoverage(t, covered, total, unc),
		"coverage: 2 of 5 changed production lines run by the diff-derived tests",
		"uncovered m.go: lines 7-8, 10")
}

func TestParseIstanbulCover(t *testing.T) {
	// hand-written to the istanbul format (what vitest's coverage-final.json
	// holds): statementMap {id: {start: {line, column}, end: {...}}}, s {id: hits}
	doc := `{"/w/src/m.ts":{"statementMap":{"0":{"start":{"line":2,"column":2},"end":{"line":2,"column":10}},"1":{"start":{"line":4,"column":4},"end":{"line":4,"column":12}},"2":{"start":{"line":4,"column":14},"end":{"line":4,"column":20}}},"s":{"0":1,"1":1,"2":0}}}`
	got, err := parseIstanbulCover([]byte(doc), "/w")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"src/m.ts": {2: true, 4: false}} // both statements on line 4 start there; one never ran
	if !reflect.DeepEqual(got, want) {
		t.Errorf("istanbul = %v, want %v", got, want)
	}
	covered, total, un := reportNumbers(got["src/m.ts"])
	wantText(t, renderCoverage(t, covered, total, map[string][]int{"src/m.ts": un}),
		"coverage: 1 of 2 changed production lines run by the diff-derived tests",
		"uncovered src/m.ts: lines 4")
}

func TestParseCoveragePyJSON(t *testing.T) {
	doc := `{"files":{"/w/lib.py":{"executed_lines":[2,3],"missing_lines":[5]}}}`
	got, err := parseCoveragePyJSON([]byte(doc), "/w")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"lib.py": {2: true, 3: true, 5: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("coverage.py JSON = %v, want %v", got, want)
	}
	covered, total, un := reportNumbers(got["lib.py"])
	wantText(t, renderCoverage(t, covered, total, map[string][]int{"lib.py": un}),
		"coverage: 2 of 3 changed production lines run by the diff-derived tests",
		"uncovered lib.py: lines 5")
}

func TestVitestCoverageAvailable(t *testing.T) {
	dir := t.TempDir()
	rc := &runCtx{opt: &options{jsRoot: "."}, wt: dir}
	if vitestCoverageAvailable(rc) {
		t.Error("coverage-v8 reported available without node_modules")
	}
	// the unavailable branch is the production one: vitestAdapter.cover
	// answers "not measured" with the reason, and writeHuman must print it.
	res, err := vitestAdapter{}.cover(context.Background(), rc, nil, nil, nil)
	if err != nil || res.Lines != nil {
		t.Fatalf("cover without the provider: %+v, %v", res, err)
	}
	var buf strings.Builder
	writeHuman(&buf, &report{Coverage: &coverageReport{Reason: "vitest: " + res.Reason}})
	wantText(t, buf.String(), "coverage: not measured: vitest: @vitest/coverage-v8 is not installed")
	pkg := filepath.Join(dir, "node_modules", "@vitest", "coverage-v8", "package.json")
	if err := os.MkdirAll(filepath.Dir(pkg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !vitestCoverageAvailable(rc) {
		t.Error("coverage-v8 not reported with node_modules/@vitest/coverage-v8/package.json present")
	}
}

// ---- end to end (Go) ----------------------------------------------------------

var covBase = map[string]string{
	"go.mod": goMod,
	"m.go":   "package fx\n\nfunc Sign(x int) int { return 0 }\n",
}

// head m.go, lines 3-11 the new Sign; lines 4, 5 the negative branch,
// 7, 8 the positive one, 10 the fallthrough.
const covHead = "package fx\n\nfunc Sign(x int) int {\n\tif x < 0 {\n\t\treturn -1\n\t}\n\tif x > 0 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n"

func uncoveredFindings(r *report) []finding {
	var out []finding
	for _, f := range r.Findings {
		if f.Detector == "uncovered_change" {
			out = append(out, f)
		}
	}
	return out
}

// The negative branch only: RED unchanged by the coverage step, which
// reports the positive branch and the fallthrough as uncovered changed
// lines (review-only findings).
func TestDiffCoverageGo(t *testing.T) {
	f := newFixture(t, covBase, map[string]string{
		"m.go":      covHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSignNegative(t *testing.T) {\n\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"sign\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestSignNegative": vRed})
	if r.ExitCode != 0 {
		t.Errorf("exit %d, want 0 (coverage never changes the exit code)", r.ExitCode)
	}
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	if !r.Coverage.Supported || r.Coverage.Covered != 2 || r.Coverage.Total != 5 {
		t.Errorf("coverage %+v, want supported, 2 of 5", *r.Coverage)
	}
	if len(r.Uncovered) != 1 || r.Uncovered[0].File != "m.go" || !reflect.DeepEqual(r.Uncovered[0].Lines, []int{7, 8, 10}) {
		t.Errorf("uncovered %+v, want [{m.go [7 8 10]}]", r.Uncovered)
	}
	got := uncoveredFindings(r)
	if len(got) != 2 {
		t.Fatalf("%d uncovered_change findings, want 2: %+v", len(got), r.Findings)
	}
	lines := []int{got[0].Line, got[1].Line}
	if !reflect.DeepEqual(lines, []int{7, 10}) {
		t.Errorf("finding lines %v, want [7 10]", lines)
	}
	for _, fd := range got {
		if !fd.Review {
			t.Errorf("uncovered_change at line %d is not review_only", fd.Line)
		}
	}
}

// Every branch runs: nothing uncovered, no finding, RED unchanged.
func TestDiffCoverageAllCovered(t *testing.T) {
	f := newFixture(t, covBase, map[string]string{
		"m.go": covHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSignAll(t *testing.T) {\n" +
			"\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"neg\")\n\t}\n" +
			"\tif Sign(5) != 1 {\n\t\tt.Fatal(\"pos\")\n\t}\n" +
			"\tif Sign(0) != 0 {\n\t\tt.Fatal(\"zero\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestSignAll": vRed})
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	if !r.Coverage.Supported || r.Coverage.Covered != r.Coverage.Total || r.Coverage.Total != 5 {
		t.Errorf("coverage %+v, want supported, 5 of 5", *r.Coverage)
	}
	if len(r.Uncovered) != 0 {
		t.Errorf("uncovered %+v, want none", r.Uncovered)
	}
	if got := uncoveredFindings(r); len(got) != 0 {
		t.Errorf("%d uncovered_change findings, want none: %+v", len(got), got)
	}
}

// --no-coverage runs nothing: supported false, the reason names the flag.
func TestDiffCoverageOff(t *testing.T) {
	f := newFixture(t, covBase, map[string]string{
		"m.go":      covHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSignNegative(t *testing.T) {\n\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"sign\")\n\t}\n}\n",
	})
	r := f.run("--no-coverage")
	expect(t, r, "RED", map[string]string{"TestSignNegative": vRed})
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	if r.Coverage.Supported {
		t.Errorf("coverage supported under --no-coverage: %+v", *r.Coverage)
	}
	if !strings.Contains(r.Coverage.Reason, "--no-coverage") {
		t.Errorf("reason %q does not name the flag", r.Coverage.Reason)
	}
	if got := uncoveredFindings(r); len(got) != 0 {
		t.Errorf("%d uncovered_change findings under --no-coverage: %+v", len(got), got)
	}
}
