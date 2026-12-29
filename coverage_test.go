// SPDX-License-Identifier: Apache-2.0

package main

// Coverage of the change: the profile parsers and the changed-line
// arithmetic (pure), plus end-to-end fixtures. The Go fixture needs no
// external runner; the pytest and Vitest fixtures run inside ./selftest.sh,
// which pins their coverage tools.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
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
	got, err := parseGoCover(context.Background(), []byte(signProfile), coverFilter{keys: map[string]string{"fx/m.go": "fx/m.go"}, lines: map[string][]int{"fx/m.go": {3, 4, 5, 6, 7, 8, 9, 10, 11}}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"fx/m.go": {4: true, 5: true, 7: false, 8: false, 10: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("profile = %v, want %v", got, want)
	}
	// two blocks on one line, one never run: the line is uncovered
	two, err := parseGoCover(context.Background(), []byte("mode: set\nfx/a.go:3.2,3.9 1 1\nfx/a.go:3.10,3.20 1 0\n"), coverFilter{keys: map[string]string{"fx/a.go": "fx/a.go"}, lines: map[string][]int{"fx/a.go": {3}}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(two, map[string]map[int]bool{"fx/a.go": {3: false}}) {
		t.Errorf("two blocks = %v, want {fx/a.go: {3: false}}", two)
	}
	// Each binary covers one block on line 3. Line 4 has a different
	// block on the same line that neither binary reached.
	const merged = `mode: set
fx/a.go:3.2,3.9 1 1
fx/a.go:3.10,3.20 1 0
fx/a.go:4.2,4.9 1 1
fx/a.go:4.10,4.20 1 0
fx/a.go:3.2,3.9 1 0
fx/a.go:3.10,3.20 1 1
fx/a.go:4.2,4.9 1 0
fx/a.go:4.10,4.20 1 0
`
	union, err := parseGoCover(context.Background(), []byte(merged), coverFilter{keys: map[string]string{"fx/a.go": "fx/a.go"}, lines: map[string][]int{"fx/a.go": {3, 4}}})
	if err != nil || !reflect.DeepEqual(union, map[string]map[int]bool{"fx/a.go": {3: true, 4: false}}) {
		t.Errorf("multiple binaries = %v, %v, want line 3 alone covered", union, err)
	}
	// atomic mode accumulates counts; a count of 7 is covered
	atomic, err := parseGoCover(context.Background(), []byte("mode: atomic\nfx/a.go:3.2,3.9 1 7\n"), coverFilter{keys: map[string]string{"fx/a.go": "fx/a.go"}, lines: map[string][]int{"fx/a.go": {3}}})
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
	cov, err := parseGoCover(context.Background(), []byte(signProfile), coverFilter{keys: map[string]string{"fx/m.go": "fx/m.go"}, lines: map[string][]int{"fx/m.go": {3, 4, 5, 6, 7, 8, 9, 10, 11}}})
	if err != nil {
		t.Fatal(err)
	}
	mapped := map[string]map[int]bool{"m.go": cov["fx/m.go"]} // the fx/ prefix mapped to the repo-relative path
	changed := map[string][]int{"m.go": {3, 4, 5, 6, 7, 8, 9, 10, 11}}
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
	got, err := parseIstanbulCover(context.Background(), []byte(doc), coverFilter{keys: map[string]string{"/w/src/m.ts": "src/m.ts"}, lines: map[string][]int{"src/m.ts": {2, 4}}})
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
	got, err := parseCoveragePyJSON(context.Background(), []byte(doc), coverFilter{keys: map[string]string{"/w/lib.py": "lib.py"}, lines: map[string][]int{"lib.py": {2, 3, 5}}})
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

// ---- the report read side -----------------------------------------------------

// readGuarded runs readReportFile with a 10 s timeout guard: a regression
// that blocks (a FIFO without O_NONBLOCK, an unbounded /dev/zero read)
// fails the test instead of hanging the suite.
func readGuarded(t *testing.T, path, root string) ([]byte, error) {
	t.Helper()
	type out struct {
		data []byte
		err  error
	}
	done := make(chan out, 1)
	go func() {
		data, err := readReportFile(context.Background(), path, root)
		done <- out{data, err}
	}()
	select {
	case o := <-done:
		return o.data, o.err
	case <-time.After(10 * time.Second):
		t.Fatalf("readReportFile(%s) did not return within 10 s", path)
		return nil, nil
	}
}

func TestReadReportFileOK(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sub", "oxred-cov.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte(`{"files":{"lib.py":{"executed_lines":[2],"missing_lines":[5]}}}`)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readGuarded(t, p, root)
	if err != nil {
		t.Fatalf("a regular file inside root was refused: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("read %q, want the file's content", got)
	}
	// The bounded reader is what makes the regular path safe at the
	// adapters: the same content behind a symlink at a report path is
	// refused. Reverting a call site to os.ReadFile follows the symlink and
	// parses the planted report — the matching subtest fails by assertion.
	for _, s := range newCoverageStubs {
		t.Run(s.name, func(t *testing.T) {
			st := s.new(t)
			real := st.report + ".real"
			writeFile(t, real, st.valid)
			if err := os.Symlink(real, st.report); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "symlink to a regular file", "coverage report")
		})
	}
}

func TestReadReportFileRejectsFIFO(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "oxred-cov.json")
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readGuarded(t, p, root); err == nil {
		t.Fatal("a FIFO was accepted as a coverage report")
	}
	// Through the adapters: the bounded open carries O_NONBLOCK (it does not
	// wait for a writer) and the fstat refuses the FIFO as not regular; an
	// unbounded open blocks until a writer shows up — coverGuarded turns the
	// hang into the failure.
	for _, s := range newCoverageStubs {
		t.Run(s.name, func(t *testing.T) {
			st := s.new(t)
			if err := syscall.Mkfifo(st.report, 0o644); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "FIFO", "coverage report")
		})
	}
}

func TestReadReportFileRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real.json")
	if err := os.WriteFile(real, []byte(`{"files":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// a symlink to a regular file in the same directory: the open refuses
	// the final component
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// a symlink to /dev/zero: reading through it would never end
	dev := filepath.Join(root, "dev.json")
	if err := os.Symlink("/dev/zero", dev); err != nil {
		t.Fatal(err)
	}
	// a symlinked parent directory outside root: the containment check
	// refuses the resolved parent
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "sub", "x.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(parent, "sub"), filepath.Join(root, "outlink")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, dev, filepath.Join(root, "outlink", "x.json")} {
		if _, err := readGuarded(t, p, root); err == nil {
			t.Errorf("%s was accepted as a coverage report", p)
		}
	}
	// Through the adapters: to a regular file in the same directory, to a
	// device, to a file outside the run directory, and — for the adapter
	// that reads through a subdirectory — through a symlinked parent.
	// (/dev/zero would model the never-ending read, but the direct case
	// above and the FIFO test already cover it; a reverted unbounded read of
	// /dev/zero would grow the test binary's memory without bound.)
	for _, s := range newCoverageStubs {
		t.Run(s.name+"/same-dir", func(t *testing.T) {
			st := s.new(t)
			real := filepath.Join(filepath.Dir(st.report), "real-"+st.name+".json")
			writeFile(t, real, st.valid)
			if err := os.Symlink(real, st.report); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "symlink to a regular file", "coverage report")
		})
		t.Run(s.name+"/device", func(t *testing.T) {
			st := s.new(t)
			if err := os.Symlink("/dev/null", st.report); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "symlink to /dev/null", "coverage report")
		})
		t.Run(s.name+"/outside", func(t *testing.T) {
			st := s.new(t)
			target := filepath.Join(t.TempDir(), "planted.json")
			writeFile(t, target, st.valid)
			if err := os.Symlink(target, st.report); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "symlink outside the run directory", "coverage report")
		})
		if s.name == "vitest" {
			t.Run(s.name+"/parent", func(t *testing.T) {
				st := s.new(t)
				cov := filepath.Dir(st.report) // the reports subdirectory, still empty
				outside := t.TempDir()
				writeFile(t, filepath.Join(outside, "coverage-final.json"), st.valid)
				if err := os.Remove(cov); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, cov); err != nil {
					t.Fatal(err)
				}
				wantRefused(t, st, "symlinked parent directory", "outside the run directory")
			})
		}
	}
}

func TestReadReportFileCap(t *testing.T) {
	root := t.TempDir()
	// exactly at the cap: a regular file, returned in full
	atCap := filepath.Join(root, "at-cap.out")
	f, err := os.Create(atCap)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxReportBytes); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := readGuarded(t, atCap, root)
	if err != nil || len(got) != maxReportBytes {
		t.Fatalf("a report at the cap: %d bytes, %v", len(got), err)
	}
	// one byte over the cap: refused as too large; the read stops at
	// cap+1 (io.LimitReader), whatever the file's true size
	overCap := filepath.Join(root, "over-cap.out")
	f, err = os.Create(overCap)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxReportBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = readGuarded(t, overCap, root)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a report over the cap: err %v, want a 'too large' error", err)
	}
	// Through the adapters: the read stops at cap+1 and refuses; an
	// unbounded read takes the whole file and parses the content.
	for _, s := range newCoverageStubs {
		t.Run(s.name, func(t *testing.T) {
			st := s.new(t)
			f, err := os.Create(st.report)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(maxReportBytes + 1); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, st, "report over the cap", "too large")
		})
	}
}

// A malformed profile line is untrusted: the error quoting it is bounded,
// never the whole line (the Reason goes into the public report).
func TestParseGoCoverErrorDoesNotEcho(t *testing.T) {
	if _, err := parseGoCover(context.Background(), []byte("mode: set\n"+strings.Repeat("x", 5000)+"\n"), coverFilter{}); err == nil || len(err.Error()) > 100 {
		t.Errorf("long malformed line: err %v (%d bytes)", err, len(err.Error()))
	}
	// control bytes would multiply under %q: the quoted form stays bounded
	if _, err := parseGoCover(context.Background(), []byte("mode: set\n"+strings.Repeat("\x01", 5000)+"\n"), coverFilter{}); err == nil || len(err.Error()) > 100 {
		t.Errorf("control-byte line: err %v (%d bytes)", err, len(err.Error()))
	}
	// a line beyond the scanner bound is an error too: bounded, content-free
	if _, err := parseGoCover(context.Background(), []byte("mode: set\n"+strings.Repeat("a", 17<<20)+"\n"), coverFilter{}); err == nil || len(err.Error()) > 100 {
		t.Errorf("oversized line: err %v (%d bytes)", err, len(err.Error()))
	}
	// Through the adapters: a malformed report behind a symlink is refused
	// before its content reaches the parser at all; a reverted call site
	// parses it, and the malformed bytes would show up in the reason (the
	// direct cases above bound the parser's own error text).
	for _, s := range newCoverageStubs {
		t.Run(s.name, func(t *testing.T) {
			st := s.new(t)
			target := filepath.Join(filepath.Dir(st.report), "evil-"+st.name)
			writeFile(t, target, st.malformed)
			if err := os.Symlink(target, st.report); err != nil {
				t.Fatal(err)
			}
			res, err := coverGuarded(t, st)
			if err != nil {
				t.Fatal(err)
			}
			if res.Lines != nil {
				t.Errorf("the malformed report was parsed: %+v", res.Lines)
			}
			if !strings.Contains(res.Reason, "coverage report") {
				t.Errorf("reason %q does not name the refused read", res.Reason)
			}
			if strings.Contains(res.Reason, string(st.malformed)) {
				t.Errorf("reason echoes the malformed report")
			}
		})
	}
}

// fakeBin writes an executable /bin/sh script that exits 0 and returns its
// path: the adapter's exec step succeeds without a real toolchain, so the
// test drives the report read that follows it.
func fakeBin(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fakebin.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- the call sites of the reader ---------------------------------------------

// The tests above read through readReportFile directly; the ones below
// drive the adapters' cover through the call sites, where the fix lives:
// reverting a call site to os.ReadFile fails them by assertion — the
// planted symlink report is parsed, the FIFO read blocks, the over-cap
// report is read without refusal. Every subtest builds its own stub, so
// the planted reports never collide inside one run directory.

// coverStub is one adapter driven to its report read: fakeBin stands in
// for the toolchain (exit 0), so cover() reaches the read of report — the
// path the coverage tool would have written under the run directory
// (rc.iso.tmp). valid is a report this adapter parses; malformed is one
// it must never echo into a Reason.
type coverStub struct {
	name      string
	rc        *runCtx
	units     []string
	only      []string
	prod      map[string][]int
	report    string
	valid     []byte
	malformed []byte
	cover     func(context.Context, *runCtx, []string, []string, map[string][]int) (coverResult, error)
}

func newGoStub(t *testing.T) coverStub {
	t.Helper()
	root := t.TempDir()
	wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
	mkdirAll(t, wt, tmp)
	writeFile(t, filepath.Join(wt, "go.mod"), []byte(goMod))
	writeFile(t, filepath.Join(wt, "m.go"), []byte("package fx\n\nfunc Sign(x int) int { return 0 }\n"))
	return coverStub{
		name: "go",
		rc: &runCtx{opt: &options{timeout: 2 * time.Minute}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ(), bins: map[string]string{"go": fakeBin(t)}}},
		units:     []string{"."},
		only:      []string{key(".", "TestSignNegative")},
		prod:      map[string][]int{"m.go": {4, 5, 7, 8, 10}},
		report:    filepath.Join(tmp, "oxred-cover-go-0.out"),
		valid:     []byte(signProfile),
		malformed: []byte("mode: set\n" + strings.Repeat("x", 5000) + "\n"),
		cover:     goAdapter{}.cover,
	}
}

func newVitestStub(t *testing.T) coverStub {
	t.Helper()
	root := t.TempDir()
	wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
	cov := filepath.Join(tmp, "vitest-cov")
	mkdirAll(t, filepath.Join(wt, "node_modules", "@vitest", "coverage-v8"),
		filepath.Join(wt, "node_modules", "vitest"), cov)
	writeFile(t, filepath.Join(wt, "node_modules", "@vitest", "coverage-v8", "package.json"), []byte("{}\n"))
	writeFile(t, filepath.Join(wt, "node_modules", "vitest", "vitest.mjs"), nil)
	doc := fmt.Sprintf(`{"%s":{"statementMap":{"0":{"start":{"line":2,"column":2},"end":{"line":2,"column":10}},"1":{"start":{"line":4,"column":4}}},"s":{"0":1,"1":0}}}`,
		filepath.Join(wt, "src", "m.ts"))
	return coverStub{
		name: "vitest",
		rc: &runCtx{opt: &options{timeout: 2 * time.Minute, jsRoot: "."}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ(), bins: map[string]string{"node": fakeBin(t)}}},
		units:     []string{"."},
		prod:      map[string][]int{"src/m.ts": {2, 4}},
		report:    filepath.Join(cov, "coverage-final.json"),
		valid:     []byte(doc),
		malformed: []byte(strings.Repeat("x", 5000)),
		cover:     vitestAdapter{}.cover,
	}
}

func newPytestStub(t *testing.T) coverStub {
	t.Helper()
	root := t.TempDir()
	wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
	mkdirAll(t, wt, tmp)
	doc := fmt.Sprintf(`{"files":{"%s":{"executed_lines":[2],"missing_lines":[5]}}}`,
		filepath.Join(wt, "lib.py"))
	return coverStub{
		name: "pytest",
		rc: &runCtx{opt: &options{timeout: 2 * time.Minute, python: fakeBin(t)}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ()}},
		units:     []string{"."},
		only:      []string{key(".", "test_lib")},
		prod:      map[string][]int{"lib.py": {2, 5}},
		report:    filepath.Join(tmp, "oxred-cov.json"),
		valid:     []byte(doc),
		malformed: []byte(strings.Repeat("x", 5000)),
		cover:     pytestAdapter{}.cover,
	}
}

// newCoverageStubs lists the three adapters in the order the tests walk
// them.
var newCoverageStubs = []struct {
	name string
	new  func(*testing.T) coverStub
}{
	{"go", newGoStub},
	{"vitest", newVitestStub},
	{"pytest", newPytestStub},
}

func mkdirAll(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// coverGuarded runs st.cover with a 10 s timeout guard: a regression that
// blocks (a FIFO open without O_NONBLOCK) fails the test instead of
// hanging the suite. The goroutine of a failed run parks in the open
// without reading, so it holds neither report bytes nor memory.
func coverGuarded(t *testing.T, st coverStub) (coverResult, error) {
	t.Helper()
	type out struct {
		res coverResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := st.cover(context.Background(), st.rc, st.units, st.only, st.prod)
		done <- out{res, err}
	}()
	select {
	case o := <-done:
		return o.res, o.err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s cover() did not return within 10 s: the report read is unbounded", st.name)
		return coverResult{}, nil
	}
}

// wantRefused: the adapter's read refused the report — no lines, and the
// reason names the refusal (marker). With the fix in place every refusal
// carries "coverage report" or the given marker; a reverted call site
// parses the planted report (Lines set) or answers with its own error text
// (marker missing) and fails here.
func wantRefused(t *testing.T, st coverStub, what, marker string) {
	t.Helper()
	res, err := coverGuarded(t, st)
	if err != nil {
		t.Fatalf("%s %s: cover failed: %v", st.name, what, err)
	}
	if res.Lines != nil {
		t.Errorf("%s %s: the planted report was parsed: %+v", st.name, what, res.Lines)
	}
	if !strings.Contains(res.Reason, marker) {
		t.Errorf("%s %s: reason %q does not name the refusal (%q)", st.name, what, res.Reason, marker)
	}
}

// The coverage adapters read the report the tool wrote back through
// readReportFile, outside the sandbox. Each subtest drives one adapter's
// cover to its read with the exec step stubbed and the report path
// pre-planted as a symlink to a regular file holding a valid report — what
// test code that outlives its runner could leave behind. The read must
// refuse it: no lines, a Reason, and the planted content never parsed.
// Reverting a call site to os.ReadFile fails the matching subtest by
// assertion: os.ReadFile follows the symlink and reads the planted report.
func TestCoverageBoundedReader(t *testing.T) {
	ctx := context.Background()
	t.Run("go", func(t *testing.T) {
		root := t.TempDir()
		wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "go.mod"), []byte(goMod), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "m.go"), []byte("package fx\n\nfunc Sign(x int) int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		planted := filepath.Join(root, "planted.out")
		if err := os.WriteFile(planted, []byte(signProfile), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(planted, filepath.Join(tmp, "oxred-cover-go-0.out")); err != nil {
			t.Fatal(err)
		}
		rc := &runCtx{opt: &options{timeout: 2 * time.Minute}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ(), bins: map[string]string{"go": fakeBin(t)}}}
		res, err := goAdapter{}.cover(ctx, rc, []string{"."}, []string{key(".", "TestSignNegative")}, map[string][]int{"m.go": {4, 5, 7, 8, 10}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Lines != nil {
			t.Errorf("the planted report was parsed: %+v", res.Lines)
		}
		if !strings.Contains(res.Reason, "coverage report") {
			t.Errorf("reason %q does not name the refused read", res.Reason)
		}
	})
	t.Run("vitest", func(t *testing.T) {
		root := t.TempDir()
		wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
		cov := filepath.Join(tmp, "vitest-cov")
		for _, d := range []string{
			filepath.Join(wt, "node_modules", "@vitest", "coverage-v8"),
			filepath.Join(wt, "node_modules", "vitest"),
			cov,
		} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(wt, "node_modules", "@vitest", "coverage-v8", "package.json"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "node_modules", "vitest", "vitest.mjs"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		planted := filepath.Join(root, "planted.json")
		doc := fmt.Sprintf(`{"%s":{"statementMap":{"0":{"start":{"line":2,"column":2},"end":{"line":2,"column":10}},"1":{"start":{"line":4,"column":4}}},"s":{"0":1,"1":0}}}`,
			filepath.Join(wt, "src", "m.ts"))
		if err := os.WriteFile(planted, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(planted, filepath.Join(cov, "coverage-final.json")); err != nil {
			t.Fatal(err)
		}
		rc := &runCtx{opt: &options{timeout: 2 * time.Minute, jsRoot: "."}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ(), bins: map[string]string{"node": fakeBin(t)}}}
		res, err := vitestAdapter{}.cover(ctx, rc, []string{"."}, nil, map[string][]int{"src/m.ts": {2, 4}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Lines != nil {
			t.Errorf("the planted report was parsed: %+v", res.Lines)
		}
		if !strings.Contains(res.Reason, "coverage report") {
			t.Errorf("reason %q does not name the refused read", res.Reason)
		}
	})
	t.Run("pytest", func(t *testing.T) {
		root := t.TempDir()
		wt, tmp := filepath.Join(root, "wt"), filepath.Join(root, "tmp")
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			t.Fatal(err)
		}
		planted := filepath.Join(root, "planted.json")
		doc := fmt.Sprintf(`{"files":{"%s":{"executed_lines":[2],"missing_lines":[5]}}}`,
			filepath.Join(wt, "lib.py"))
		if err := os.WriteFile(planted, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(planted, filepath.Join(tmp, "oxred-cov.json")); err != nil {
			t.Fatal(err)
		}
		rc := &runCtx{opt: &options{timeout: 2 * time.Minute, python: fakeBin(t)}, wt: wt, out: tmp,
			iso: &isolation{tmp: tmp, env: os.Environ()}}
		res, err := pytestAdapter{}.cover(ctx, rc, []string{"."}, []string{key(".", "test_lib")}, map[string][]int{"lib.py": {2, 5}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Lines != nil {
			t.Errorf("the planted report was parsed: %+v", res.Lines)
		}
		if !strings.Contains(res.Reason, "coverage report") {
			t.Errorf("reason %q does not name the refused read", res.Reason)
		}
	})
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

// reexecTest is a test file whose parent process runs only the positive
// branch of covHead's Sign and whose child, the same test binary returning
// normally through testing, runs only the negative one.
func reexecTest(pkg, imp, sign string) string {
	return "package " + pkg + "\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"testing\"\n" + imp + ")\n\n" +
		"func TestSignSplit(t *testing.T) {\n" +
		"\tif os.Getenv(\"SIGN_CHILD\") == \"1\" {\n" +
		"\t\tif " + sign + "(-5) != -1 {\n\t\t\tt.Fatal(\"neg\")\n\t\t}\n\t\treturn\n\t}\n" +
		"\tif " + sign + "(5) != 1 {\n\t\tt.Fatal(\"pos\")\n\t}\n" +
		"\texe, err := os.Executable()\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
		"\tcmd := exec.Command(exe, \"-test.run=^TestSignSplit$\")\n" +
		"\tcmd.Env = append(os.Environ(), \"SIGN_CHILD=1\")\n" +
		"\tif out, err := cmd.CombinedOutput(); err != nil {\n\t\tt.Fatalf(\"%v: %s\", err, out)\n\t}\n}\n"
}

// A re-executed test binary counts: line 5 runs only in the child, 7 and 8
// only in the parent, and 10 in neither, so 10 alone stays uncovered. The
// workspace case has two modules, one with two packages, and internal and
// external test packages.
func TestDiffCoverageGoReexecChild(t *testing.T) {
	const base = "package fx\n\nfunc Sign(x int) int { return 0 }\n"
	for _, tc := range []struct {
		name       string
		base, head map[string]string
		files      []string
	}{
		{"package", covBase, map[string]string{
			"m.go":      covHead,
			"m_test.go": reexecTest("fx", "", "Sign"),
		}, []string{"m.go"}},
		{"workspace", map[string]string{
			"go.work":    "go 1.22\n\nuse (\n\t./a\n\t./b\n)\n",
			"a/go.mod":   "module fxa\n\ngo 1.22\n",
			"b/go.mod":   "module fxb\n\ngo 1.22\n",
			"a/m.go":     base,
			"a/sub/m.go": base,
			"b/m.go":     base,
		}, map[string]string{
			"a/m.go":          covHead,
			"a/sub/m.go":      covHead,
			"b/m.go":          covHead,
			"a/m_test.go":     reexecTest("fx", "", "Sign"),
			"a/sub/m_test.go": reexecTest("fx_test", "\n\tfx \"fxa/sub\"\n", "fx.Sign"),
			"b/m_test.go":     reexecTest("fx_test", "\n\tfx \"fxb\"\n", "fx.Sign"),
		}, []string{"a/m.go", "a/sub/m.go", "b/m.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFixture(t, tc.base, tc.head).run("--no-line-mutants")
			if r.Coverage == nil {
				t.Fatal("no coverage report")
			}
			n := len(tc.files)
			if !r.Coverage.Supported || r.Coverage.Reason != "" || r.Coverage.Covered != 4*n || r.Coverage.Total != 5*n {
				t.Errorf("coverage %+v, want supported, %d of %d", *r.Coverage, 4*n, 5*n)
			}
			got, want := map[string][]int{}, map[string][]int{}
			for _, u := range r.Uncovered {
				got[u.File] = u.Lines
			}
			for _, f := range tc.files {
				want[f] = []int{10}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("uncovered %v, want %v", got, want)
			}
		})
	}
}

// perTestFixture changes lines 4 (Neg), 8 (Dbl) and 12 (Seed, which package
// initialisation also runs). Two packages have a TestNeg, and TestLate does
// late when it is the only test selected, which no combined run does.
func perTestFixture(t *testing.T, late string) *fixture {
	t.Helper()
	const src = "package fx\n\nfunc Neg(x int) int {\n\treturn %s\n}\n\nfunc Dbl(x int) int {\n\treturn %s\n}\n\nfunc Seed() int {\n\treturn %s\n}\n\nvar seed = Seed()\n"
	test := func(name, call, want string) string {
		return "\nfunc " + name + "(t *testing.T) {\n\tif " + call + " != " + want + " {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n"
	}
	return newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   fmt.Sprintf(src, "0", "0", "0"),
	}, map[string]string{
		"m.go": fmt.Sprintf(src, "-x", "2 * x", "7"),
		"m_test.go": "package fx\n\nimport \"testing\"\n" +
			test("TestNeg", "Neg(1)", "-1") + test("TestDbl", "Dbl(2)", "4") + test("TestSeed", "Seed()", "7"),
		"late_test.go": "package fx\n\nimport (\n\t\"flag\"\n\t\"os\"\n\t\"testing\"\n)\n\nvar _ = os.Args\n\n" +
			"func TestLate(t *testing.T) {\n\tif Neg(2) != -2 {\n\t\tt.Fatal(\"wrong\")\n\t}\n" +
			"\tif flag.Lookup(\"test.run\").Value.String() == \"^TestLate$\" {\n\t\t" + late + "\n\t}\n}\n",
		"sub/m_test.go": "package sub\n\nimport (\n\t\"testing\"\n\n\t\"fx\"\n)\n" + test("TestNeg", "fx.Dbl(3)", "6"),
	})
}

// executedByTest is the per-test evidence of the measured tests of r.
func executedByTest(r *report) map[string][]uncoveredFile {
	got := map[string][]uncoveredFile{}
	for _, tr := range r.Tests {
		if tr.Executed != nil {
			got[key(tr.Unit, tr.Name)] = tr.Executed
		}
	}
	return got
}

// Each test gets only the lines its own run executes: not those of another
// test, of a test of the same name in another package, or of package
// initialisation. TestSeed is measured with no hit; TestLate, which skips
// when it runs alone, is not measured although it passed in the combined
// run. Mutations: drop the noTest check from executedLines and TestSeed
// fails; drop the oPass check from coverPerTest and TestLate fails.
func TestPerTestCoverageGo(t *testing.T) {
	f := perTestFixture(t, "t.Skip(\"alone\")")
	t.Setenv(testCoverageEnv, "")
	off := f.run("--no-line-mutants")
	if off.Coverage == nil || !off.Coverage.Supported {
		t.Fatalf("coverage %+v, want supported", off.Coverage)
	}
	if got := executedByTest(off); off.Coverage.PerTest != nil || len(got) != 0 {
		t.Errorf("per-test evidence without the opt-in: %+v, %v", off.Coverage.PerTest, got)
	}

	t.Setenv(testCoverageEnv, "1")
	on := f.run("--no-line-mutants")
	if on.Coverage == nil || on.Coverage.PerTest == nil {
		t.Fatalf("coverage %+v, want per_test", on.Coverage)
	}
	if want := (perTestReport{Eligible: 5, Measured: 4}); *on.Coverage.PerTest != want {
		t.Errorf("per_test %+v, want %+v", *on.Coverage.PerTest, want)
	}
	want := map[string][]uncoveredFile{
		".::TestNeg":   {{File: "m.go", Lines: []int{4}}},
		".::TestDbl":   {{File: "m.go", Lines: []int{8}}},
		".::TestSeed":  {},
		"sub::TestNeg": {{File: "m.go", Lines: []int{8}}},
	}
	if got := executedByTest(on); !reflect.DeepEqual(got, want) {
		t.Errorf("executed %v, want %v", got, want)
	}
	on.Coverage.PerTest = nil
	if on.Verdict != off.Verdict || *on.Coverage != *off.Coverage || !reflect.DeepEqual(on.Uncovered, off.Uncovered) {
		t.Errorf("the opt-in changed the run: %s %+v, was %s %+v", on.Verdict, *on.Coverage, off.Verdict, *off.Coverage)
	}

	none := f.run("--no-line-mutants", "--no-coverage")
	if got := executedByTest(none); none.Coverage == nil || none.Coverage.Supported || none.Coverage.PerTest != nil || len(got) != 0 {
		t.Errorf("per-test evidence under --no-coverage: %+v, %v", none.Coverage, got)
	}
}

// The lines a re-executed child runs belong to the test that started it.
func TestPerTestCoverageGoReexecChild(t *testing.T) {
	t.Setenv(testCoverageEnv, "1")
	r := newFixture(t, covBase, map[string]string{
		"a_test.go": "//go:build oxred_excluded_fixture\n\npackage ignored\nfunc TestSignSplit() {}\n",
		"m.go":      covHead,
		"m_test.go": reexecTest("fx", "", "Sign"),
	}).run("--no-line-mutants")
	want := map[string][]uncoveredFile{".::TestSignSplit": {{File: "m.go", Lines: []int{4, 5, 7, 8}}}}
	if got := executedByTest(r); !reflect.DeepEqual(got, want) {
		t.Errorf("executed %v, want %v", got, want)
	}
}

// A test that writes into the clone only when it runs alone is an ERROR, as
// in every other run. Mutation: drop the restore call from coverPerTest and
// this fails by assertion.
func TestPerTestCoverageGoDirtyClone(t *testing.T) {
	t.Setenv(testCoverageEnv, "1")
	r := perTestFixture(t, "_ = os.WriteFile(\"stray.txt\", nil, 0o644)").run("--no-line-mutants")
	if r.Verdict != "ERROR" || !strings.Contains(r.Error, "tree not clean") {
		t.Errorf("verdict %s (%s), want ERROR for the dirty clone", r.Verdict, r.Error)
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

// --fail-on uncovered_change is the one path where coverage touches the
// verdict: the TestDiffCoverageGo fixture's RED becomes FLAGGED and the
// exit code 0 becomes 18; the findings themselves do not change.
func TestDiffCoverageFailOn(t *testing.T) {
	f := newFixture(t, covBase, map[string]string{
		"m.go":      covHead,
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSignNegative(t *testing.T) {\n\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"sign\")\n\t}\n}\n",
	})
	r := f.run("--fail-on", "uncovered_change")
	expect(t, r, "FLAGGED", map[string]string{"TestSignNegative": vRed}, "uncovered_change")
	if r.ExitCode != 18 {
		t.Errorf("exit %d, want 18 (FLAGGED)", r.ExitCode)
	}
	if r.Coverage == nil || !r.Coverage.Supported || r.Coverage.Covered != 2 || r.Coverage.Total != 5 {
		t.Errorf("coverage %+v, want supported, 2 of 5", r.Coverage)
	}
	got := uncoveredFindings(r)
	if len(got) != 2 {
		t.Fatalf("%d uncovered_change findings, want 2", len(got))
	}
	for _, fd := range got {
		if !fd.Gates {
			t.Errorf("uncovered_change at line %d is not gated", fd.Line)
		}
	}
}

// Real pytest-cov report: the negative branch is covered, the positive
// branch and fallthrough stay uncovered.
func TestDiffCoveragePytestRealReport(t *testing.T) {
	py := os.Getenv("OXRED_PYTHON")
	if py == "" {
		t.Skip("OXRED_PYTHON unset outside ./selftest.sh")
	}
	base := "def sign(x):\n    return 0\n"
	head := "def sign(x):\n    if x < 0:\n        return -1\n    if x > 0:\n        return 1\n    return 0\n"
	f := newFixture(t, map[string]string{"lib.py": base}, map[string]string{
		"lib.py":            head,
		"tests/test_lib.py": "from lib import sign\n\ndef test_negative():\n    assert sign(-2) == -1\n",
	})
	r := f.run("--python", py)
	expect(t, r, "RED", map[string]string{"test_negative": vRed})
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	t.Logf("pytest coverage %+v uncovered %+v reason %q", *r.Coverage, r.Uncovered, r.Coverage.Reason)
	if !r.Coverage.Supported || r.Coverage.Covered != 2 || r.Coverage.Total != 4 {
		t.Errorf("coverage %+v, want supported, 2 of 4", *r.Coverage)
	}
	if len(r.Uncovered) != 1 || r.Uncovered[0].File != "lib.py" || !reflect.DeepEqual(r.Uncovered[0].Lines, []int{4, 5}) {
		t.Errorf("uncovered %+v, want [{lib.py [4 5]}]", r.Uncovered)
	}
}

// Real @vitest/coverage-v8 istanbul report through the intersection parser.
func TestDiffCoverageVitestRealReport(t *testing.T) {
	nm := os.Getenv("OXRED_NODE_MODULES")
	if nm == "" {
		t.Skip("OXRED_NODE_MODULES unset outside ./selftest.sh")
	}
	pkg := "{\"type\":\"module\"}\n"
	base := "export function sign(x: number): number {\n  return 0\n}\n"
	head := "export function sign(x: number): number {\n  if (x < 0) {\n    return -1\n  }\n  if (x > 0) {\n    return 1\n  }\n  return 0\n}\n"
	f := newFixture(t, map[string]string{
		"package.json": pkg, ".gitignore": "node_modules\n", "src/m.ts": base,
	}, map[string]string{
		"src/m.ts":      head,
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { sign } from './m'\n\nit('negative sign', () => {\n  expect(sign(-2)).toBe(-1)\n})\n",
	})
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "RED", map[string]string{"negative sign": vRed})
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	t.Logf("vitest coverage %+v uncovered %+v reason %q", *r.Coverage, r.Uncovered, r.Coverage.Reason)
	if !r.Coverage.Supported || r.Coverage.Covered != 2 || r.Coverage.Total != 4 {
		t.Errorf("coverage %+v, want supported, 2 of 4", *r.Coverage)
	}
	if len(r.Uncovered) != 1 || r.Uncovered[0].File != "src/m.ts" || !reflect.DeepEqual(r.Uncovered[0].Lines, []int{5, 6}) {
		t.Errorf("uncovered %+v, want [{src/m.ts [5 6]}]", r.Uncovered)
	}
}

// The coverage tool failure path, end to end. No fixture fails honestly
// under -coverpkg alone (instrumentation is semantics-preserving), so the
// head test refuses to run under the coverage flags: it passes at head and
// decides the revert ladder as usual (RED), and only the coverage `go
// test` exits non-zero. oxred must keep it a coverage Reason — never an
// ERROR — and still print the verdict and exit code.
func TestDiffCoverageToolFailure(t *testing.T) {
	f := newFixture(t, covBase, map[string]string{
		"m.go": covHead,
		"m_test.go": "package fx\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n)\n\n" +
			"func TestSignNegative(t *testing.T) {\n" +
			"\tfor _, a := range os.Args {\n" +
			"\t\tif strings.Contains(a, \"coverprofile\") {\n" +
			"\t\t\tt.Fatal(\"refusing to run under coverage\")\n" +
			"\t\t}\n" +
			"\t}\n" +
			"\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"sign\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestSignNegative": vRed})
	if r.ExitCode != 0 {
		t.Errorf("exit %d, want 0: a coverage tool failure must not touch the verdict", r.ExitCode)
	}
	if r.Coverage == nil {
		t.Fatal("no coverage report")
	}
	if r.Coverage.Supported {
		t.Errorf("a failed coverage tool counted as measured: %+v", *r.Coverage)
	}
	if !strings.Contains(r.Coverage.Reason, "go test failed under coverage") {
		t.Errorf("coverage reason %q, want the fixed tool-failure reason", r.Coverage.Reason)
	}
	if strings.Contains(r.Coverage.Reason, "refusing to run under coverage") {
		t.Errorf("coverage reason echoes test output: %q", r.Coverage.Reason)
	}
	if got := uncoveredFindings(r); len(got) != 0 {
		t.Errorf("%d uncovered_change findings, want none: %+v", len(got), got)
	}
}

func TestPerTestSelection(t *testing.T) {
	const a = `{"Action":"pass","Package":"fx","Test":"TestA"}` + "\n"
	const b = `{"Action":"pass","Package":"fx","Test":"TestB"}` + "\n"
	const done = `{"Action":"pass","Package":"fx"}` + "\n"
	for _, tc := range []struct {
		name, events string
		want         bool
	}{{"", done, true}, {"", a + done, false}, {"TestA", a + done, true},
		{"TestA", b + done, false}, {"TestA", a + b + done, false}, {"TestA", done, false}} {
		if got := isolatedGoResult(procResult{Stdout: []byte(tc.events)}, "fx", ".", tc.name, ""); got != tc.want {
			t.Errorf("selection %q events %q: got %v", tc.name, tc.events, got)
		}
	}
	profile := map[string]map[int]bool{"x.go": {1: true, 2: true, 3: true}}
	control := map[string]map[int]bool{"x.go": {2: false, 3: true}}
	if got := executedLines(profile, control, profile); !reflect.DeepEqual(got, []uncoveredFile{{File: "x.go", Lines: []int{2}}}) {
		t.Errorf("only line 2 has a confirmed zero in the baseline, got %v", got)
	}
}

func TestPerTestCoverageLimit(t *testing.T) {
	var tests strings.Builder
	tests.WriteString("package fx\nimport \"testing\"\n")
	for i := 8; i >= 0; i-- {
		fmt.Fprintf(&tests, "func TestCase%d(t *testing.T) { if F()!=1 { t.Fatal() } }\n", i)
	}
	t.Setenv(testCoverageEnv, "1")
	r := newFixture(t, map[string]string{"go.mod": goMod, "m.go": "package fx\nfunc F() int { return 0 }\n"},
		map[string]string{"m.go": "package fx\nfunc F() int { return 1 }\n", "m_test.go": tests.String()}).run("--no-line-mutants")
	if r.Coverage == nil || r.Coverage.PerTest == nil || *r.Coverage.PerTest != (perTestReport{Eligible: 9, Measured: 8}) {
		t.Fatalf("expected 8 of 9 measurements, got %+v, %s", r.Coverage, r.Error)
	}
	hits := executedByTest(r)
	if len(hits) != 8 || hits[".::TestCase8"] != nil || len(hits[".::TestCase0"]) != 1 {
		t.Fatalf("unexpected selection: %+v", hits)
	}
}

func TestPerTestMixedStartupBlocks(t *testing.T) {
	t.Setenv(testCoverageEnv, "1")
	r := newFixture(t, map[string]string{"go.mod": goMod, "m.go": "package fx\nfunc F(x bool) int { return 0 }\n"}, map[string]string{
		"m.go": "package fx\nfunc F(x bool) int { if x { return 1 }; return 0 }\n",
		"m_test.go": `package fx
import "testing"
func init() { F(false) }
func TestBranch(t *testing.T) { if F(true) != 1 {t.Fatal()} }
`,
	}).run("--no-line-mutants")
	if r.Coverage == nil || r.Coverage.Covered != 1 {
		t.Fatalf("expected one fully covered line, got %+v", r.Coverage)
	}
	if lines, ok := executedByTest(r)[".::TestBranch"]; !ok || len(lines) != 0 {
		t.Fatalf("startup already reached the line, got %v", executedByTest(r))
	}
}

func TestPerTestSelectionOverridden(t *testing.T) {
	t.Setenv(testCoverageEnv, "1")
	r := newFixture(t, map[string]string{"go.mod": goMod, "m.go": "package fx\nfunc F() int { return 0 }\n"}, map[string]string{
		"m.go": "package fx\nfunc F() int { return 1 }\n",
		"m_test.go": `package fx
import ("testing"; "flag"; "os")
func TestMain(m *testing.M) { flag.Parse(); flag.Set("test.run", "."); os.Exit(m.Run()) }
func TestA(t *testing.T) { if F()!=1 {t.Fatal()} }
func TestB(t *testing.T) { if F()!=1 {t.Fatal()} }
`,
	}).run("--no-line-mutants")
	if r.Coverage == nil || r.Coverage.PerTest == nil || r.Coverage.PerTest.Eligible != 2 || r.Coverage.PerTest.Measured != 0 || len(executedByTest(r)) != 0 {
		t.Fatalf("unexpected evidence for forced tests: %+v, %v", r.Coverage, executedByTest(r))
	}
}
