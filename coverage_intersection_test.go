// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type reportFSOp struct{ op, path string }

func installCountingReportFS(t *testing.T) *[]reportFSOp {
	t.Helper()
	old := reportFilesystem
	ops := &[]reportFSOp{}
	reportFilesystem = reportFileSystem{
		evalSymlinks: func(p string) (string, error) {
			*ops = append(*ops, reportFSOp{"evalsymlinks", p})
			return old.evalSymlinks(p)
		},
		openFile: func(p string, flag int, perm os.FileMode) (reportFile, error) {
			*ops = append(*ops, reportFSOp{"open", p})
			return old.openFile(p, flag, perm)
		},
		stat: func(f reportFile) (os.FileInfo, error) {
			*ops = append(*ops, reportFSOp{"stat", f.Name()})
			return old.stat(f)
		},
	}
	t.Cleanup(func() { reportFilesystem = old })
	return ops
}

func assertOnlyReaderCalls(t *testing.T, ops *[]reportFSOp, root, report string) {
	t.Helper()
	if len(*ops) != 4 {
		t.Fatalf("reader filesystem operation count = %d, want 4: %#v", len(*ops), *ops)
	}
	allowed := map[string]bool{root: true, filepath.Dir(report): true, report: true}
	for _, op := range *ops {
		if !allowed[op.path] {
			t.Fatalf("report-derived filesystem operation %s %q", op.op, op.path)
		}
	}
}

func writeNumberedFile(t *testing.T, path string, lines int) {
	t.Helper()
	var b strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func plantEscapeFixture(t *testing.T, wt string) string {
	t.Helper()
	outside := t.TempDir()
	writeNumberedFile(t, filepath.Join(outside, "planted"), 40)
	if err := os.Symlink(outside, filepath.Join(wt, "escape")); err != nil {
		t.Fatal(err)
	}
	return outside
}

func assertNoHostileLines(t *testing.T, lines map[string]map[int]bool, rel string) {
	t.Helper()
	if len(lines) != 1 {
		t.Fatalf("coverage files = %#v, want only %q", lines, rel)
	}
	if _, ok := lines[rel]; !ok {
		t.Fatalf("coverage for %q missing: %#v", rel, lines)
	}
	for _, bad := range []int{12, 13, 90, 91} {
		if _, ok := lines[rel][bad]; ok {
			t.Fatalf("hostile report line %d reached coverage: %#v", bad, lines[rel])
		}
	}
}

// T1: hostile keys can name parent escapes, absolute outside paths, and a
// symlinked directory, but the only filesystem operations are the bounded
// reader's operations for the one report path.
func TestCoverageIntersectionNoReportFilesystemAccess(t *testing.T) {
	t.Run("go", func(t *testing.T) {
		st := newGoStub(t)
		outside := plantEscapeFixture(t, st.rc.wt)
		st.prod["m.go"] = append(append([]int{}, st.prod["m.go"]...), 12, 13)
		hostile := []string{
			"../../outside/planted.go",
			filepath.Join(outside, "planted.go"),
			filepath.Join(st.rc.wt, "escape", "planted.go"),
			"escape/planted.go",
		}
		report := signProfile
		for _, k := range hostile {
			report += k + ":12.1,13.80 1 1\n" + k + ":90.1,91.80 1 1\n"
		}
		if err := os.WriteFile(st.report, []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
		ops := installCountingReportFS(t)
		res, err := coverGuarded(t, st)
		if err != nil {
			t.Fatal(err)
		}
		assertOnlyReaderCalls(t, ops, st.rc.iso.tmp, st.report)
		assertNoHostileLines(t, res.Lines, "m.go")
	})
	t.Run("pytest", func(t *testing.T) {
		st := newPytestStub(t)
		outside := plantEscapeFixture(t, st.rc.wt)
		st.prod["lib.py"] = append(append([]int{}, st.prod["lib.py"]...), 12, 13)
		valid := filepath.Join(st.rc.wt, "lib.py")
		file := map[string]any{"executed_lines": []int{2}, "missing_lines": []int{5}}
		hostileFile := map[string]any{"executed_lines": []int{12, 13, 90, 91}, "missing_lines": []int{}}
		files := map[string]any{
			valid:                                file,
			"../../outside/planted.py":           hostileFile,
			filepath.Join(outside, "planted.py"): hostileFile,
			filepath.Join(st.rc.wt, "escape", "planted.py"): hostileFile,
			"escape/planted.py":                             hostileFile,
		}
		data, _ := json.Marshal(map[string]any{"files": files})
		if err := os.WriteFile(st.report, data, 0o644); err != nil {
			t.Fatal(err)
		}
		ops := installCountingReportFS(t)
		res, err := coverGuarded(t, st)
		if err != nil {
			t.Fatal(err)
		}
		assertOnlyReaderCalls(t, ops, st.rc.iso.tmp, st.report)
		assertNoHostileLines(t, res.Lines, "lib.py")
		if !res.Lines["lib.py"][2] || res.Lines["lib.py"][5] {
			t.Fatalf("valid pytest coverage not preserved: %#v", res.Lines["lib.py"])
		}
	})
	t.Run("vitest", func(t *testing.T) {
		st := newVitestStub(t)
		outside := plantEscapeFixture(t, st.rc.wt)
		st.prod["src/m.ts"] = append(append([]int{}, st.prod["src/m.ts"]...), 12, 13)
		valid := filepath.Join(st.rc.wt, "src", "m.ts")
		entry := func(lines ...int) map[string]any {
			sm := map[string]any{}
			s := map[string]any{}
			for i, line := range lines {
				id := fmt.Sprint(i)
				sm[id] = map[string]any{"start": map[string]any{"line": line, "column": 0}, "end": map[string]any{"line": line, "column": 10}}
				s[id] = 1
			}
			return map[string]any{"statementMap": sm, "s": s}
		}
		validEntry := map[string]any{
			"statementMap": map[string]any{
				"0": map[string]any{"start": map[string]any{"line": 2, "column": 0}, "end": map[string]any{"line": 2, "column": 10}},
				"1": map[string]any{"start": map[string]any{"line": 4, "column": 0}, "end": map[string]any{"line": 4, "column": 10}},
			},
			"s": map[string]any{"0": 1, "1": 0},
		}
		hostileEntry := entry(12, 13, 90, 91)
		data, _ := json.Marshal(map[string]any{
			valid:                                validEntry,
			"../../outside/planted.ts":           hostileEntry,
			filepath.Join(outside, "planted.ts"): hostileEntry,
			filepath.Join(st.rc.wt, "escape", "planted.ts"): hostileEntry,
			"escape/planted.ts":                             hostileEntry,
		})
		if err := os.WriteFile(st.report, data, 0o644); err != nil {
			t.Fatal(err)
		}
		ops := installCountingReportFS(t)
		res, err := coverGuarded(t, st)
		if err != nil {
			t.Fatal(err)
		}
		assertOnlyReaderCalls(t, ops, st.rc.iso.tmp, st.report)
		assertNoHostileLines(t, res.Lines, "src/m.ts")
		if !res.Lines["src/m.ts"][2] || res.Lines["src/m.ts"][4] {
			t.Fatalf("valid vitest coverage not preserved: %#v", res.Lines["src/m.ts"])
		}
	})
}

// T2a: a huge Go block is an intersection test, never an expansion.
func TestCoverageGoHugeBlockBounded(t *testing.T) {
	filter := coverFilter{keys: map[string]string{"p/f.go": "f.go"}, lines: map[string][]int{"f.go": {1, 2, 3}}}
	start := time.Now()
	got, err := parseGoCover(context.Background(), []byte("mode: set\np/f.go:1.1,2000000000.5 1 1\n"), filter)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("huge block took %v, want immediate intersection", elapsed)
	}
	for _, line := range []int{1, 2, 3} {
		if !got["f.go"][line] {
			t.Fatalf("changed line %d not covered: %#v", line, got)
		}
	}
}

// T2b: a coverage.py array of more than twenty million entries is streamed;
// after collection the live heap is a small constant over the one-line diff.
func TestCoveragePyHugeArrayBounded(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "cov.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"files":{"lib.py":{"executed_lines":[`); err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("1,", 1_000_000)
	for i := 0; i < 20; i++ {
		if _, err := f.WriteString(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString(`1],"missing_lines":[]}}}`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() >= maxReportBytes {
		t.Fatalf("generated report size err=%v size=%d", err, st.Size())
	}
	filter := coverFilter{keys: map[string]string{"lib.py": "lib.py"}, lines: map[string][]int{"lib.py": {1}}}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	got, err := readAndParseReport(context.Background(), path, root, func(ctx context.Context, data []byte) (map[string]map[int]bool, error) {
		return parseCoveragePyJSON(ctx, data, filter)
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	delta := int64(after.Alloc) - int64(before.Alloc)
	totalDelta := int64(after.TotalAlloc) - int64(before.TotalAlloc)
	t.Logf("live delta %d bytes, total allocation delta %d bytes", delta, totalDelta)
	if delta > 8<<20 {
		t.Fatalf("live heap grew by %d bytes for one changed line, want bounded by the diff", delta)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("twenty-million-entry array took %v, want well under the report budget", elapsed)
	}
	if !got["lib.py"][1] {
		t.Fatalf("changed line missing after streaming parse: %#v", got)
	}
}

// T2c: a hostile istanbul statementMap hits the retained-entry cap before a
// report-sized collection can exist.
func TestCoverageIstanbulStatementCapBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"/w/src/m.ts":{"statementMap":{`)
	for i := 0; i < 100000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%d":{"start":{"line":2,"column":0},"end":{"line":2,"column":1}}`, i)
	}
	b.WriteString(`},"s":{}}}`)
	filter := coverFilter{keys: map[string]string{"/w/src/m.ts": "src/m.ts"}, lines: map[string][]int{"src/m.ts": {2}}}
	start := time.Now()
	_, err := parseIstanbulCover(context.Background(), []byte(b.String()), filter)
	if err != errIstanbulCap {
		t.Fatalf("error = %v, want %v", err, errIstanbulCap)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("capped statementMap took %v, want immediate refusal", elapsed)
	}
}

type slowReportFile struct {
	reportFile
	delay time.Duration
	chunk int
}

func (s slowReportFile) Read(p []byte) (int, error) {
	if len(p) > s.chunk {
		p = p[:s.chunk]
	}
	time.Sleep(s.delay)
	return s.reportFile.Read(p)
}

func installSlowReportReader(t *testing.T, delay time.Duration, chunk int) {
	t.Helper()
	old := reportFilesystem
	reportFilesystem = reportFileSystem{
		evalSymlinks: old.evalSymlinks,
		openFile: func(p string, flag int, perm os.FileMode) (reportFile, error) {
			f, err := old.openFile(p, flag, perm)
			if err != nil {
				return nil, err
			}
			return slowReportFile{reportFile: f, delay: delay, chunk: chunk}, nil
		},
		stat: old.stat,
	}
	t.Cleanup(func() { reportFilesystem = old })
}

// T4: report expiry is a fixed unavailable reason with no partial lines;
// parent cancellation remains the separate interrupted path.
func TestCoverageReportBudgetAndParentCancellation(t *testing.T) {
	t.Run("budget expiry", func(t *testing.T) {
		old := coverageReportBudget
		coverageReportBudget = 40 * time.Millisecond
		t.Cleanup(func() { coverageReportBudget = old })
		st := newGoStub(t)
		if err := os.WriteFile(st.report, []byte(strings.Repeat(signProfile, 20)), 0o644); err != nil {
			t.Fatal(err)
		}
		installSlowReportReader(t, time.Millisecond, 8)
		start := time.Now()
		res, err := coverGuarded(t, st)
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("expired report took %v, want about the shrunken budget", elapsed)
		}
		if res.Lines != nil {
			t.Fatalf("partial lines survived budget expiry: %#v", res.Lines)
		}
		if res.Reason != errCoverageBudget.Error() {
			t.Fatalf("reason %q, want %q", res.Reason, errCoverageBudget.Error())
		}
	})
	t.Run("parent cancellation", func(t *testing.T) {
		old := coverageReportBudget
		coverageReportBudget = 5 * time.Second
		t.Cleanup(func() { coverageReportBudget = old })
		fx := newFixture(t, covBase, map[string]string{"m.go": covHead, "m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestSignNegative(t *testing.T) {\n\tif Sign(-5) != -1 {\n\t\tt.Fatal(\"sign\")\n\t}\n}\n"})
		head := strings.TrimSpace(gitT(t, fx.dir, "rev-parse", "HEAD"))
		tmp := t.TempDir()
		rc := &runCtx{
			opt:    &options{timeout: 2 * time.Minute},
			repo:   fx.dir,
			base:   fx.base,
			head:   head,
			mb:     fx.base,
			wt:     fx.dir,
			wtReal: fx.dir,
			out:    tmp,
			iso:    &isolation{tmp: tmp, env: os.Environ(), bins: map[string]string{"go": fakeBin(t)}},
		}
		if err := os.WriteFile(filepath.Join(tmp, "oxred-cover-go-0.out"), []byte(strings.Repeat(signProfile, 20)), 0o644); err != nil {
			t.Fatal(err)
		}
		installSlowReportReader(t, time.Millisecond, 8)
		tr := &testReport{Head: []tres{{O: oPass}, {O: oPass}}}
		r := &runner{
			rc:      rc,
			rep:     &report{},
			prod:    []string{"m.go"},
			status:  map[string]byte{"m.go": 'M'},
			targets: []*target{{ad: goAdapter{}, unit: ".", key: key(".", "TestSignNegative"), name: ".::TestSignNegative", tr: tr}},
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		start := time.Now()
		if err := r.coverage(ctx, &tree{}); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("parent cancellation took %v, want prompt interruption", elapsed)
		}
		if !strings.Contains(r.rep.Coverage.Reason, "interrupted") {
			t.Fatalf("coverage reason %q, want interrupted", r.rep.Coverage.Reason)
		}
		if strings.Contains(r.rep.Coverage.Reason, errCoverageBudget.Error()) {
			t.Fatalf("parent cancellation misreported as budget expiry: %q", r.rep.Coverage.Reason)
		}
	})
}

// T3: untrusted report content, keys, tool output, and changed-file names do
// not reach a fixed coverage Reason or the rendered reports.
func TestCoverageReasonsNeverEchoUntrustedContent(t *testing.T) {
	marker := "ZZ-PLANTED-MARKER"
	var reasons []string

	st := newGoStub(t)
	if err := os.WriteFile(st.report, []byte("mode: set\n"+marker+" not a profile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := coverGuarded(t, st)
	if err != nil {
		t.Fatal(err)
	}
	reasons = append(reasons, res.Reason)

	stp := newPytestStub(t)
	if err := os.WriteFile(stp.report, []byte(`{"files":{"`+marker+`":{"executed_lines":[1]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := coverGuarded(t, stp)
	if err != nil {
		t.Fatal(err)
	}
	reasons = append(reasons, resp.Reason)

	stv := newVitestStub(t)
	if err := os.WriteFile(stv.report, []byte(`{"`+marker+`":`), 0o644); err != nil {
		t.Fatal(err)
	}
	resv, err := coverGuarded(t, stv)
	if err != nil {
		t.Fatal(err)
	}
	reasons = append(reasons, resv.Reason)

	// A failing coverage tool can print the marker; the exit status is all
	// that may survive in the Reason.
	stg := newGoStub(t)
	if err := os.WriteFile(stg.rc.iso.bins["go"], []byte("#!/bin/sh\necho "+marker+" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resg, err := coverGuarded(t, stg)
	if err != nil {
		t.Fatal(err)
	}
	reasons = append(reasons, resg.Reason)

	// A hostile changed-file name in a failing diff is counted, not quoted.
	badName := marker + ".go"
	tr := &testReport{Head: []tres{{O: oPass}, {O: oPass}}}
	r := &runner{
		rc:      &runCtx{opt: &options{}, repo: filepath.Join(t.TempDir(), "missing"), mb: "base", head: "head"},
		rep:     &report{},
		prod:    []string{badName},
		status:  map[string]byte{badName: 'M'},
		targets: []*target{{ad: goAdapter{}, unit: ".", key: key(".", "TestX"), tr: tr}},
	}
	if err := r.coverage(context.Background(), &tree{}); err != nil {
		t.Fatal(err)
	}
	reasons = append(reasons, r.rep.Coverage.Reason)

	joined := strings.Join(reasons, ";")
	if strings.Contains(joined, marker) {
		t.Fatalf("coverage reasons echo the planted marker: %q", joined)
	}
	rep := &report{Coverage: &coverageReport{Reason: joined}}
	var human bytes.Buffer
	writeHuman(&human, rep)
	if strings.Contains(human.String(), marker) {
		t.Fatalf("human report echoes the planted marker:\n%s", human.String())
	}
	jsonBytes, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jsonBytes), marker) {
		t.Fatalf("JSON report echoes the planted marker: %s", jsonBytes)
	}
}

// T5 order cases: istanbul's sibling objects and coverage.py's line lists
// must not depend on JSON member order.
func TestCoverageIntersectionsJSONKeyOrder(t *testing.T) {
	istanbul := `{"/w/src/m.ts":{"s":{"0":1,"1":0},"statementMap":{"0":{"start":{"line":2,"column":0},"end":{"line":2,"column":9}},"1":{"start":{"line":4,"column":0},"end":{"line":4,"column":9}}}}}`
	got, err := parseIstanbulCover(context.Background(), []byte(istanbul), coverFilter{keys: map[string]string{"/w/src/m.ts": "src/m.ts"}, lines: map[string][]int{"src/m.ts": {2, 4}}})
	if err != nil {
		t.Fatal(err)
	}
	if !got["src/m.ts"][2] || got["src/m.ts"][4] {
		t.Fatalf("istanbul s-before-statementMap = %#v", got)
	}
	py := `{"files":{"/w/lib.py":{"missing_lines":[5],"executed_lines":[2,5]}}}`
	got, err = parseCoveragePyJSON(context.Background(), []byte(py), coverFilter{keys: map[string]string{"/w/lib.py": "lib.py"}, lines: map[string][]int{"lib.py": {2, 5}}})
	if err != nil {
		t.Fatal(err)
	}
	if !got["lib.py"][2] || !got["lib.py"][5] {
		t.Fatalf("coverage.py missing-before-executed = %#v", got)
	}
}
