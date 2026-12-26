// SPDX-License-Identifier: Apache-2.0

package main

// Coverage of the change: which added or modified production lines the
// diff-derived tests that passed at head execute. Review-only: the result
// never changes the verdict or the exit code; one uncovered_change finding
// per contiguous range of uncovered lines, gated only by an explicit
// --fail-on uncovered_change.
//
// Reports are written by the code under test, so their content is hostile
// input. The parsers below are intersection filters: the diff already told
// oxred which lines matter, and a report entry is only tested for exact
// membership in that trusted set. Report content is never turned into a
// filesystem path, a line-range expansion, or a report-sized collection.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// maxReportBytes caps the coverage reports oxred reads back: a forged
// report can be arbitrarily large and its bytes would land in the parsers
// (and, worst case, the process), so the read stops at the cap.
const maxReportBytes = 64 << 20

// coverageReportBudget is the one wall-clock budget for reading and parsing
// one report. Tests shrink it; production keeps it generous enough for a
// capped report on a loaded machine.
var coverageReportBudget = 30 * time.Second

var (
	errCoverageBudget  = errors.New("coverage report exceeded the time budget")
	errMalformedReport = errors.New("coverage report malformed")
	errIstanbulCap     = errors.New("coverage report statement table exceeds the changed-line bound")
)

// reportFile is the part of *os.File readReportFile needs. The interface is
// also the test seam: a test can slow reads down without changing the open,
// stat or containment checks.
type reportFile interface {
	io.ReadCloser
	Stat() (os.FileInfo, error)
	Name() string
}

// reportFileSystem is the single filesystem seam of the coverage reader.
// Nothing elsewhere in report parsing resolves, opens or stats a path.
type reportFileSystem struct {
	evalSymlinks func(string) (string, error)
	openFile     func(string, int, os.FileMode) (reportFile, error)
	stat         func(reportFile) (os.FileInfo, error)
}

var reportFilesystem = reportFileSystem{
	evalSymlinks: filepath.EvalSymlinks,
	openFile: func(p string, flag int, perm os.FileMode) (reportFile, error) {
		return os.OpenFile(p, flag, perm)
	},
	stat: func(f reportFile) (os.FileInfo, error) { return f.Stat() },
}

// readReportFile reads a coverage report the coverage tool wrote under the
// run directory's root (rc.iso.tmp) back for oxred, outside the sandbox.
// Test code that outlives its runner (an atexit hook, a late signal
// handler) can replace the report path, so the read:
//
//   - resolves the path's parent directory and refuses anything that does
//     not land inside root (a symlinked parent points the read elsewhere);
//   - opens with O_NOFOLLOW and O_NONBLOCK (a symlink or FIFO at the path
//     fails the open instead of redirecting the read or blocking it);
//   - stats the open file descriptor and refuses anything that is not a
//     regular file (FIFO, device, symlink target on a platform without
//     O_NOFOLLOW);
//   - reads at most maxReportBytes bytes and refuses a larger report.
//
// Every refusal is fixed text: neither report content nor a report-derived
// path can reach a coverage Reason.
func readReportFile(ctx context.Context, path, root string) ([]byte, error) {
	realRoot, err := reportFilesystem.evalSymlinks(root)
	if err != nil {
		return nil, errors.New("coverage report run directory unreadable")
	}
	realDir, err := reportFilesystem.evalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("coverage report directory unreadable")
	}
	if rel, err := filepath.Rel(realRoot, realDir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("coverage report directory is outside the run directory")
	}
	f, err := reportFilesystem.openFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open coverage report")
	}
	defer f.Close()
	st, err := reportFilesystem.stat(f)
	if err != nil {
		return nil, errors.New("cannot stat coverage report")
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("coverage report is not a regular file")
	}
	var out []byte
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			if len(out)+n > maxReportBytes {
				return nil, fmt.Errorf("coverage report too large (cap %d MiB)", maxReportBytes>>20)
			}
			out = append(out, buf[:n]...)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return out, nil
			}
			return nil, errors.New("cannot read coverage report")
		}
	}
}

// readAndParseReport wraps read plus parse of one report in the single
// wall-clock budget. Parent cancellation is returned as the parent's error;
// expiry of only the report budget becomes errCoverageBudget.
func readAndParseReport(ctx context.Context, path, root string, parse func(context.Context, []byte) (map[string]map[int]bool, error)) (map[string]map[int]bool, error) {
	reportCtx, cancel := context.WithTimeout(ctx, coverageReportBudget)
	defer cancel()
	data, err := readReportFile(reportCtx, path, root)
	var out map[string]map[int]bool
	if err == nil {
		out, err = parse(reportCtx, data)
	}
	if err != nil {
		if reportCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errCoverageBudget
		}
		return nil, err
	}
	return out, nil
}

// coverResult is one adapter's coverage measurement: repo-relative file ->
// executable changed line -> executed by the run. A non-empty Reason with
// nil Lines means "not measured, and why" (a missing coverage tool is a
// reason, never a failed run). With non-nil Lines it flags a partial result.
// Cmd is the command that produced the data,
// recorded by the runner like every other command (see runResult.Cmd).
type coverResult struct {
	Lines  map[string]map[int]bool
	Reason string
	Cmd    string
}

// coverLang maps an adapter to the code language of the production files it
// can cover.
var coverLang = map[string]string{"go": "go", "vitest": "ts", "pytest": "py", "rust": "rust"}

// headPassing: the targets whose two head runs both passed. Their tests are
// the diff-derived tests re-run with coverage at head.
func (r *runner) headPassing() []*target {
	var out []*target
	for _, tg := range r.targets {
		if len(tg.tr.Head) == 2 && tg.tr.Head[0].O == oPass && tg.tr.Head[1].O == oPass {
			out = append(out, tg)
		}
	}
	return out
}

// changedLines are the sorted, deduplicated added or modified lines of path
// at head: for every -U0 hunk, each h.New[i] is the new-side line
// h.NewStart+i. A diff failure is returned: the caller records it as a
// fixed coverage Reason instead of silently counting the file as having no
// changed lines.
func (r *runner) changedLines(ctx context.Context, path string) ([]int, error) {
	seen := map[int]bool{}
	hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, path)
	if err != nil {
		return nil, err
	}
	for _, h := range hs {
		for i := range h.New {
			seen[h.NewStart+i] = true
		}
	}
	out := make([]int, 0, len(seen))
	for l := range seen {
		out = append(out, l)
	}
	sort.Ints(out)
	return out, nil
}

// coverage measures the changed production lines of r.prod (status A or M,
// code language go/ts/py) against the head-passing diff-derived tests, run
// once more with coverage on. An error is an ERROR like any other runner
// error; a coverage tool failure (non-zero exit, no report) is only a
// Reason, and so is a cancelled context: what was measured is kept and nil
// is returned, so the verdict already decided is still printed.
func (r *runner) coverage(ctx context.Context, t *tree) error {
	if r.rc.opt.noCoverage {
		r.rep.Coverage = &coverageReport{Reason: "off: --no-coverage"}
		return nil
	}
	passing := r.headPassing()
	if len(passing) == 0 {
		r.rep.Coverage = &coverageReport{Reason: "no diff-derived test passed at head"}
		return nil
	}
	files := map[string][]string{} // code language -> changed production files
	for _, p := range r.prod {
		if r.status[p] != 'A' && r.status[p] != 'M' {
			continue
		}
		if l := codeLang(p); l != "" {
			files[l] = append(files[l], p)
		}
	}
	if len(files) == 0 {
		r.rep.Coverage = &coverageReport{Reason: "the diff changes no code production file"}
		return nil
	}

	// The trusted half of the intersection is computed before any report is
	// read: repo-relative path -> sorted changed new-side lines. A file whose
	// diff cannot be read has no trusted set, so it is not measured at all;
	// only the count reaches the public Reason.
	changed := map[string][]int{}
	var reasons []string
	diffFailures, interrupted := 0, false
diffLoop:
	for _, lfs := range files {
		for _, p := range lfs {
			lines, err := r.changedLines(ctx, p)
			if err != nil {
				if ctx.Err() != nil {
					reasons = append(reasons, "interrupted")
					interrupted = true
					break diffLoop
				}
				diffFailures++
				continue
			}
			if len(lines) > 0 {
				changed[p] = lines
			}
		}
	}
	if diffFailures > 0 {
		reasons = append(reasons, fmt.Sprintf("%d changed files have no readable diff", diffFailures))
	}

	cov := map[string]map[int]bool{}
	measured := map[string]bool{} // adapter name -> measured
	ran := false
	var goKeys []string // the Go tests of the combined run
	var goProd map[string][]int
	if !interrupted {
		for _, a := range allAdapters {
			lf := files[coverLang[a.name()]]
			if len(lf) == 0 {
				continue
			}
			prod := map[string][]int{}
			for _, p := range lf {
				if lines, ok := changed[p]; ok {
					prod[p] = lines
				}
			}
			if len(prod) == 0 {
				continue
			}
			var us, ks []string
			for _, tg := range passing {
				if tg.ad.name() == a.name() {
					us = append(us, tg.unit)
					ks = append(ks, tg.key)
				}
			}
			if len(us) == 0 {
				reasons = append(reasons, a.name()+": no diff-derived test passed at head")
				continue
			}
			ks = uniq(ks)
			if a.name() == "go" {
				goKeys, goProd = ks, prod
			}
			res, err := a.cover(ctx, r.rc, uniq(us), ks, prod)
			if res.Cmd != "" {
				ran = true
				r.cmd("[coverage] " + res.Cmd)
			}
			if err != nil {
				if ctx.Err() != nil {
					reasons = append(reasons, "interrupted")
					interrupted = true
					break
				}
				return err
			}
			if res.Reason != "" {
				reasons = append(reasons, a.name()+": "+res.Reason)
			}
			if res.Lines == nil {
				continue
			}
			measured[a.name()] = true
			for f, lines := range res.Lines {
				if cov[f] == nil {
					cov[f] = map[int]bool{}
				}
				for l, hit := range lines {
					cov[f][l] = cov[f][l] || hit
				}
			}
		}
	}
	if !interrupted && ran {
		// a test that wrote into the clone during a coverage run is still an ERROR
		if err := t.restore(ctx); err != nil {
			return err
		}
	}
	var perTest *perTestReport
	if len(goKeys) > 0 && os.Getenv(testCoverageEnv) == "1" {
		perTest = &perTestReport{Eligible: len(goKeys)}
		if !interrupted && measured["go"] {
			executed, cmds, err := goAdapter{}.coverPerTest(ctx, r.rc, goKeys, goProd, cov, t.restore)
			for _, c := range cmds {
				r.cmd("[per-test coverage] " + c)
			}
			if err != nil && ctx.Err() == nil {
				return err
			}
			perTest.Measured = len(executed)
			for _, tg := range passing {
				if tg.ad.name() == "go" {
					tg.tr.Executed = executed[tg.key]
				}
			}
		}
	}
	missing := 0
	for _, a := range allAdapters {
		if !measured[a.name()] {
			continue
		}
		lang := coverLang[a.name()]
		for p := range changed {
			if codeLang(p) != lang {
				continue
			}
			if _, ok := cov[p]; !ok {
				missing++
			}
		}
	}
	if missing > 0 {
		reasons = append(reasons, fmt.Sprintf("%d changed files not in the coverage data", missing))
	}
	covered, total, unc := changedLineCoverage(changed, cov)
	var un []uncoveredFile
	for _, f := range sortedFiles(unc) {
		un = append(un, uncoveredFile{File: f, Lines: unc[f]})
	}
	for _, u := range un {
		for _, g := range lineGroups(u.Lines) {
			r.add("uncovered_change", u.File, g[0], "",
				fmt.Sprintf("lines %s: no diff-derived test executes these changed lines", lineRanges(g)),
				"review only: execution is not assertion, and an error path may be unreachable by design")
			r.rep.Findings[len(r.rep.Findings)-1].Review = true
		}
	}
	r.rep.Coverage = &coverageReport{Supported: len(measured) > 0, Covered: covered, Total: total, Reason: strings.Join(reasons, "; "), PerTest: perTest}
	r.rep.Uncovered = un
	return nil
}

// sortedFiles returns the sorted keys of a file -> lines map (uncovered files).
func sortedFiles(m map[string][]int) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// changedLineCoverage intersects the changed lines with the coverage data:
// Total counts the changed lines executable in cov (a changed line with no
// coverage entry counts nowhere), Covered those executed, uncovered the rest
// (lines ascending per file).
func changedLineCoverage(changed map[string][]int, cov map[string]map[int]bool) (int, int, map[string][]int) {
	covered, total := 0, 0
	unc := map[string][]int{}
	for f, lines := range changed {
		for _, l := range lines {
			exec, ok := cov[f][l]
			if !ok {
				continue
			}
			total++
			if exec {
				covered++
			} else {
				unc[f] = append(unc[f], l)
			}
		}
	}
	for f := range unc {
		sort.Ints(unc[f])
	}
	return covered, total, unc
}

// lineRanges formats sorted line numbers as "7-8, 10".
func lineRanges(ls []int) string {
	var parts []string
	for _, g := range lineGroups(ls) {
		if len(g) == 1 {
			parts = append(parts, strconv.Itoa(g[0]))
		} else {
			parts = append(parts, strconv.Itoa(g[0])+"-"+strconv.Itoa(g[len(g)-1]))
		}
	}
	return strings.Join(parts, ", ")
}

// lineGroups splits line numbers into contiguous ascending runs.
func lineGroups(ls []int) [][]int {
	if len(ls) == 0 {
		return nil
	}
	s := append([]int{}, ls...)
	sort.Ints(s)
	var out [][]int
	start := 0
	for i := 1; i <= len(s); i++ {
		if i == len(s) || s[i] != s[i-1]+1 {
			out = append(out, s[start:i])
			start = i
		}
	}
	return out
}

// coverFilter is the immutable trusted half of one report parse. keys are
// exact report keys built from trusted data only; lines are the sorted
// changed lines of the repo-relative file the key denotes.
type coverFilter struct {
	keys  map[string]string
	lines map[string][]int
}

func (f coverFilter) lookup(key string) (rel string, lines []int, ok bool) {
	rel, ok = f.keys[key]
	if !ok {
		return "", nil, false
	}
	return rel, f.lines[rel], true
}

// realWT is the symlink-resolved clone root computed once by the runner.
// Unit-test run contexts that do not set it use wt itself.
func (rc *runCtx) realWT() string {
	if rc.wtReal != "" {
		return rc.wtReal
	}
	return rc.wt
}

// cloneCoverKeys is the fixed set of exact keys coverage.py and istanbul
// use for one trusted repo-relative file: relative, absolute under the
// clone, and absolute under the resolved clone root. No report string is
// involved in building them.
func cloneCoverKeys(rc *runCtx, repoRel string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(filepath.ToSlash(repoRel))
	for _, root := range []string{rc.wt, rc.realWT()} {
		add(filepath.Join(root, repoRel))
	}
	return out
}

func pathFilter(keys []string, repoRel string, into map[string]string) {
	for _, k := range keys {
		into[k] = repoRel
	}
}

const maxProfileLineBytes = 4096 + 64

// parseGoCover reads a go test coverage profile as an intersection filter.
// A block "file:SL.SC,EL.EC N COUNT" never expands: only changed lines in
// [SL,last] are visited by binary search. An end column of 1 means the
// block ends at the start of line EL, so the last covered line is EL-1. A
// line is executable when some block covers it, and covered only when every
// distinct block covering it has COUNT > 0 in at least one test binary.
func parseGoCover(ctx context.Context, data []byte, filter coverFilter) (map[string]map[int]bool, error) {
	return parseGoBlocks(ctx, data, filter, false)
}

// A startup control excludes a line if any block ran. A coverage claim
// requires every block, even when a line spans multiple branches.
func parseGoBlocks(ctx context.Context, data []byte, filter coverFilter, anyBlock bool) (map[string]map[int]bool, error) {
	// With -coverpkg, each test binary may report the very same block,
	// including zero counts for packages exercised by another binary.
	type block struct {
		file                     string
		sl, startCol, el, endCol int
	}
	hits := map[block]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024), maxProfileLineBytes)
	out := map[string]map[int]bool{}
	iterations := 0
	for sc.Scan() {
		iterations++
		if iterations%2048 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "mode:") {
			continue
		}
		i := strings.LastIndex(ln, ":")
		if i <= 0 {
			return nil, errMalformedReport
		}
		rel, lines, ok := filter.lookup(ln[:i])
		if !ok {
			continue
		}
		if out[rel] == nil {
			out[rel] = map[int]bool{}
		}
		f := strings.Fields(ln[i+1:])
		if len(f) != 3 {
			return nil, errMalformedReport
		}
		pos := strings.SplitN(f[0], ",", 2)
		if len(pos) != 2 {
			return nil, errMalformedReport
		}
		count, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, errMalformedReport
		}
		parsePos := func(s string) (int, int, error) {
			lc := strings.SplitN(s, ".", 2)
			if len(lc) != 2 {
				return 0, 0, errMalformedReport
			}
			l, err1 := strconv.Atoi(lc[0])
			c, err2 := strconv.Atoi(lc[1])
			if err1 != nil || err2 != nil {
				return 0, 0, errMalformedReport
			}
			return l, c, nil
		}
		sl, startCol, err := parsePos(pos[0])
		if err != nil {
			return nil, err
		}
		el, ec, err := parsePos(pos[1])
		if err != nil {
			return nil, err
		}
		if sl < 1 || el < 1 || el < sl {
			return nil, errMalformedReport
		}
		last := el
		if ec == 1 {
			last-- // the block ends at the start of line EL: line EL-1 is the last
		}
		if last < sl {
			continue
		}
		lo := sort.SearchInts(lines, sl)
		if lo == len(lines) || lines[lo] > last {
			continue
		}
		key := block{rel, sl, startCol, el, ec}
		hits[key] = hits[key] || count > 0
		// Keep the auxiliary map bounded even with forged column numbers.
		if len(hits) > 1<<18 {
			return nil, fmt.Errorf("too many distinct Go coverage blocks on changed lines")
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errMalformedReport
	}
	for b, hit := range hits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lines := filter.lines[b.file]
		for _, l := range lines[sort.SearchInts(lines, b.sl):] {
			if l > b.el || (l == b.el && b.endCol == 1) {
				break
			}
			prev, seen := out[b.file][l]
			if anyBlock {
				out[b.file][l] = prev || hit
			} else {
				out[b.file][l] = (!seen || prev) && hit
			}
		}
	}
	return out, nil
}

// jsonWalker is a token stream with context checks. Tokens are inspected
// and discarded; object and array contents are never decoded into Go
// collections.
type jsonWalker struct {
	dec *json.Decoder
	ctx context.Context
	ops int
}

func newJSONWalker(ctx context.Context, data []byte) *jsonWalker {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return &jsonWalker{dec: dec, ctx: ctx}
}

func (w *jsonWalker) token() (json.Token, error) {
	w.ops++
	if w.ops%2048 == 0 {
		if err := w.ctx.Err(); err != nil {
			return nil, err
		}
	}
	tok, err := w.dec.Token()
	if err != nil {
		// A syntax error can quote input bytes. Report parsing exposes only
		// the fixed malformed-report reason.
		return nil, errMalformedReport
	}
	return tok, nil
}

func (w *jsonWalker) more() bool { return w.dec.More() }

func jsonExpectOpen(w *jsonWalker, want json.Delim) error {
	tok, err := w.token()
	if err != nil {
		return err
	}
	if tok != want {
		return errMalformedReport
	}
	return nil
}

func jsonExpectClose(w *jsonWalker, want json.Delim) error {
	tok, err := w.token()
	if err != nil {
		return err
	}
	if tok != want {
		return errMalformedReport
	}
	return nil
}

func jsonKey(w *jsonWalker) (string, error) {
	tok, err := w.token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errMalformedReport
	}
	return s, nil
}

// skipJSONValue consumes one JSON value without storing any part of it. The
// loop is iterative, so nested unknown data cannot grow the call stack.
func skipJSONValue(w *jsonWalker) error {
	tok, err := w.token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil // a primitive is already consumed
	}
	if d != '{' && d != '[' {
		return errMalformedReport
	}
	depth := 1
	for depth > 0 {
		if w.more() {
			tok, err := w.token()
			if err != nil {
				return err
			}
			if d, ok := tok.(json.Delim); ok {
				if d != '{' && d != '[' {
					return errMalformedReport
				}
				depth++
			}
			continue
		}
		tok, err := w.token()
		if err != nil {
			return err
		}
		d, ok := tok.(json.Delim)
		if !ok || (d != '}' && d != ']') {
			return errMalformedReport
		}
		depth--
	}
	return nil
}

func jsonDocumentEnd(w *jsonWalker) error {
	if _, err := w.dec.Token(); err != io.EOF {
		return errMalformedReport
	}
	return nil
}

func jsonInt(w *jsonWalker) (int, error) {
	tok, err := w.token()
	if err != nil {
		return 0, err
	}
	n, ok := tok.(json.Number)
	if !ok {
		return 0, errMalformedReport
	}
	i64, err := n.Int64()
	if err != nil {
		return 0, errMalformedReport
	}
	i := int(i64)
	if int64(i) != i64 {
		return 0, errMalformedReport
	}
	return i, nil
}

func changedLine(lines []int, n int) bool {
	i := sort.SearchInts(lines, n)
	return i < len(lines) && lines[i] == n
}

const (
	lineExecutable = 1
	lineCovered    = 2
)

// parseCoveragePyJSON reads a coverage.py JSON report as a token stream.
// Executable lines are the union of executed_lines and missing_lines;
// covered lines are the executed ones. Per-line state is two bits and only
// ever exists for changed lines, so list order in the object cannot make a
// missing entry erase an executed one.
func parseCoveragePyJSON(ctx context.Context, data []byte, filter coverFilter) (map[string]map[int]bool, error) {
	w := newJSONWalker(ctx, data)
	seen := map[string]bool{}
	states := map[string]map[int]int{}
	if err := jsonExpectOpen(w, '{'); err != nil {
		return nil, err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return nil, err
		}
		if key != "files" {
			if err := skipJSONValue(w); err != nil {
				return nil, err
			}
			continue
		}
		if err := parseCoveragePyFiles(w, filter, seen, states); err != nil {
			return nil, err
		}
	}
	if err := jsonExpectClose(w, '}'); err != nil {
		return nil, err
	}
	if err := jsonDocumentEnd(w); err != nil {
		return nil, err
	}
	out := map[string]map[int]bool{}
	for rel := range seen {
		out[rel] = map[int]bool{}
	}
	for rel, lines := range states {
		for l, st := range lines {
			out[rel][l] = st&lineCovered != 0
		}
	}
	return out, nil
}

func parseCoveragePyFiles(w *jsonWalker, filter coverFilter, seen map[string]bool, states map[string]map[int]int) error {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return err
		}
		rel, lines, ok := filter.lookup(key)
		if !ok {
			if err := skipJSONValue(w); err != nil {
				return err
			}
			continue
		}
		seen[rel] = true
		if states[rel] == nil {
			states[rel] = map[int]int{}
		}
		if err := parseCoveragePyFile(w, lines, states[rel]); err != nil {
			return err
		}
	}
	return jsonExpectClose(w, '}')
}

func parseCoveragePyFile(w *jsonWalker, changed []int, state map[int]int) error {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return err
		}
		var bits int
		switch key {
		case "executed_lines":
			bits = lineExecutable | lineCovered
		case "missing_lines":
			bits = lineExecutable
		default:
			if err := skipJSONValue(w); err != nil {
				return err
			}
			continue
		}
		if err := parseCoveragePyLineArray(w, changed, state, bits); err != nil {
			return err
		}
	}
	return jsonExpectClose(w, '}')
}

func parseCoveragePyLineArray(w *jsonWalker, changed []int, state map[int]int, bits int) error {
	if err := jsonExpectOpen(w, '['); err != nil {
		return err
	}
	for w.more() {
		n, err := jsonInt(w)
		if err != nil {
			return err
		}
		if changedLine(changed, n) {
			state[n] |= bits
		}
	}
	return jsonExpectClose(w, ']')
}

type istanbulStmt struct {
	line  int
	count int64
}

// istanbulRetainedCap bounds the statement ids retained for one file. Real
// istanbul output can put several statements on one source line; the small
// multiple covers that without letting a forged statementMap grow memory
// past a function of the diff.
func istanbulRetainedCap(changedLines int) int { return 4*changedLines + 16 }

// Statement ids are small decimal strings in real istanbul output. Longer
// ids are refused before one can become retained memory.
const maxIstanbulStatementIDBytes = 64

// parseIstanbulCover reads istanbul JSON in two passes over the in-memory
// bytes: first statementMap (retaining only statements whose start line is
// a changed line), then s (their counts). Two passes make the order of the
// sibling objects irrelevant; neither pass materialises the report.
func parseIstanbulCover(ctx context.Context, data []byte, filter coverFilter) (map[string]map[int]bool, error) {
	statements, err := parseIstanbulStatements(ctx, data, filter)
	if err != nil {
		return nil, err
	}
	if err := parseIstanbulCounts(ctx, data, filter, statements); err != nil {
		return nil, err
	}
	out := map[string]map[int]bool{}
	for rel, stmts := range statements {
		out[rel] = map[int]bool{}
		for _, st := range stmts {
			c := st.count > 0
			prev, seen := out[rel][st.line]
			out[rel][st.line] = (!seen || prev) && c
		}
	}
	return out, nil
}

func parseIstanbulStatements(ctx context.Context, data []byte, filter coverFilter) (map[string]map[string]istanbulStmt, error) {
	w := newJSONWalker(ctx, data)
	out := map[string]map[string]istanbulStmt{}
	if err := jsonExpectOpen(w, '{'); err != nil {
		return nil, err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return nil, err
		}
		rel, lines, ok := filter.lookup(key)
		if !ok {
			if err := skipJSONValue(w); err != nil {
				return nil, err
			}
			continue
		}
		if out[rel] == nil {
			out[rel] = map[string]istanbulStmt{}
		}
		if err := parseIstanbulFileStatements(w, lines, out[rel]); err != nil {
			return nil, err
		}
	}
	if err := jsonExpectClose(w, '}'); err != nil {
		return nil, err
	}
	if err := jsonDocumentEnd(w); err != nil {
		return nil, err
	}
	return out, nil
}

func parseIstanbulFileStatements(w *jsonWalker, changed []int, out map[string]istanbulStmt) error {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return err
		}
		if key != "statementMap" {
			if err := skipJSONValue(w); err != nil {
				return err
			}
			continue
		}
		if err := jsonExpectOpen(w, '{'); err != nil {
			return err
		}
		for w.more() {
			id, err := jsonKey(w)
			if err != nil {
				return err
			}
			line, err := parseIstanbulStatement(w)
			if err != nil {
				return err
			}
			if !changedLine(changed, line) {
				continue
			}
			if len(id) > maxIstanbulStatementIDBytes {
				return errMalformedReport
			}
			if _, exists := out[id]; !exists && len(out) >= istanbulRetainedCap(len(changed)) {
				return errIstanbulCap
			}
			out[id] = istanbulStmt{line: line}
		}
		if err := jsonExpectClose(w, '}'); err != nil {
			return err
		}
	}
	return jsonExpectClose(w, '}')
}

func parseIstanbulStatement(w *jsonWalker) (int, error) {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return 0, err
	}
	line := -1
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return 0, err
		}
		if key != "start" {
			if err := skipJSONValue(w); err != nil {
				return 0, err
			}
			continue
		}
		n, err := parseIstanbulLocation(w)
		if err != nil {
			return 0, err
		}
		line = n
	}
	if err := jsonExpectClose(w, '}'); err != nil {
		return 0, err
	}
	if line < 1 {
		return 0, errMalformedReport
	}
	return line, nil
}

func parseIstanbulLocation(w *jsonWalker) (int, error) {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return 0, err
	}
	line := -1
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return 0, err
		}
		if key != "line" {
			if err := skipJSONValue(w); err != nil {
				return 0, err
			}
			continue
		}
		n, err := jsonInt(w)
		if err != nil {
			return 0, err
		}
		line = n
	}
	if err := jsonExpectClose(w, '}'); err != nil {
		return 0, err
	}
	if line < 1 {
		return 0, errMalformedReport
	}
	return line, nil
}

func parseIstanbulCounts(ctx context.Context, data []byte, filter coverFilter, statements map[string]map[string]istanbulStmt) error {
	w := newJSONWalker(ctx, data)
	if err := jsonExpectOpen(w, '{'); err != nil {
		return err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return err
		}
		rel, _, ok := filter.lookup(key)
		if !ok {
			if err := skipJSONValue(w); err != nil {
				return err
			}
			continue
		}
		if err := parseIstanbulFileCounts(w, statements[rel]); err != nil {
			return err
		}
	}
	if err := jsonExpectClose(w, '}'); err != nil {
		return err
	}
	return jsonDocumentEnd(w)
}

func parseIstanbulFileCounts(w *jsonWalker, statements map[string]istanbulStmt) error {
	if err := jsonExpectOpen(w, '{'); err != nil {
		return err
	}
	for w.more() {
		key, err := jsonKey(w)
		if err != nil {
			return err
		}
		if key != "s" {
			if err := skipJSONValue(w); err != nil {
				return err
			}
			continue
		}
		if err := jsonExpectOpen(w, '{'); err != nil {
			return err
		}
		for w.more() {
			id, err := jsonKey(w)
			if err != nil {
				return err
			}
			n, err := jsonInt(w)
			if err != nil {
				return err
			}
			if st, ok := statements[id]; ok {
				st.count = int64(n)
				statements[id] = st
			}
		}
		if err := jsonExpectClose(w, '}'); err != nil {
			return err
		}
	}
	return jsonExpectClose(w, '}')
}

func mergeCoverLines(dst, src map[string]map[int]bool) {
	for rel, lines := range src {
		if dst[rel] == nil {
			dst[rel] = map[int]bool{}
		}
		for l, hit := range lines {
			dst[rel][l] = dst[rel][l] || hit
		}
	}
}
