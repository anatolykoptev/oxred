// SPDX-License-Identifier: Apache-2.0

package main

// Coverage of the change: which added or modified production lines the
// diff-derived tests that passed at head execute. Review-only: the result
// never changes the verdict or the exit code; one uncovered_change finding
// per contiguous range of uncovered lines, gated only by an explicit
// --fail-on uncovered_change.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// coverResult is one adapter's coverage measurement: repo-relative file ->
// executable line -> executed by the run. A non-empty Reason with nil Lines
// means "not measured, and why" (a missing coverage tool is a reason, never
// a failed run). Cmd is the command that produced the data, recorded by the
// runner like every other command (see runResult.Cmd).
type coverResult struct {
	Lines  map[string]map[int]bool
	Reason string
	Cmd    string
}

// coverLang maps an adapter to the code language of the production files it
// can cover.
var coverLang = map[string]string{"go": "go", "vitest": "ts", "pytest": "py"}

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

// changedLines are the added or modified lines of path at head: for every
// -U0 hunk, each h.New[i] is the new-side line h.NewStart+i.
func (r *runner) changedLines(ctx context.Context, path string) map[int]bool {
	out := map[int]bool{}
	hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, path)
	if err != nil {
		return out
	}
	for _, h := range hs {
		for i := range h.New {
			out[h.NewStart+i] = true
		}
	}
	return out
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
	cov := map[string]map[int]bool{}
	var reasons []string
	measured := map[string]bool{} // adapter name -> measured
	interrupted, ran := false, false
	for _, a := range allAdapters {
		lf := files[coverLang[a.name()]]
		if len(lf) == 0 {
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
		res, err := a.cover(ctx, r.rc, uniq(us), uniq(ks), lf)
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
		if res.Lines == nil {
			reasons = append(reasons, a.name()+": "+res.Reason)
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
	if !interrupted && ran {
		// a test that wrote into the clone during a coverage run is still an ERROR
		if err := t.restore(ctx); err != nil {
			return err
		}
	}
	for _, a := range allAdapters {
		if !measured[a.name()] {
			continue
		}
		for _, p := range files[coverLang[a.name()]] {
			if _, ok := cov[p]; !ok {
				reasons = append(reasons, p+": not in the coverage data")
			}
		}
	}
	changed := map[string]map[int]bool{}
	for _, lfs := range files {
		for _, p := range lfs {
			changed[p] = r.changedLines(ctx, p)
		}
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
	r.rep.Coverage = &coverageReport{Supported: len(measured) > 0, Covered: covered, Total: total, Reason: strings.Join(reasons, "; ")}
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
func changedLineCoverage(changed, cov map[string]map[int]bool) (int, int, map[string][]int) {
	covered, total := 0, 0
	unc := map[string][]int{}
	for f, lines := range changed {
		for l := range lines {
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

// treeRel maps an absolute report path to a clone-relative one, retrying
// through the symlink-resolved worktree root (a runner may report the
// realpath of a symlinked tmp dir), as vitestAdapter.run does. A path that
// is already relative is taken as clone-relative.
func treeRel(wt, p string) (string, bool) {
	rel := func(base string) (string, bool) {
		r, err := filepath.Rel(base, p)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", false
		}
		return filepath.ToSlash(r), true
	}
	if !filepath.IsAbs(p) {
		c := filepath.Clean(p)
		if c == ".." || strings.HasPrefix(c, "../") {
			return "", false
		}
		return filepath.ToSlash(c), true
	}
	if r, ok := rel(wt); ok {
		return r, true
	}
	if r2, err := filepath.EvalSymlinks(wt); err == nil {
		if r, ok := rel(r2); ok {
			return r, true
		}
	}
	return "", false
}

// parseGoCover reads a go test coverage profile. A block
// "file:SL.SC,EL.EC N COUNT" covers lines SL..EL, except that an end column
// of 1 means the block ends at the start of line EL, so the last covered
// line is EL-1. A line is executable when some block covers it, and covered
// only when every block covering it has COUNT > 0 (two blocks on one line,
// one never run, means the line is uncovered). Keys are the profile's file
// names (Go import paths); the caller maps them onto the repository.
func parseGoCover(data []byte) (map[string]map[int]bool, error) {
	type block struct {
		file       string
		sl, el, ec int
		count      int
	}
	var blocks []block
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "mode:") {
			continue
		}
		i := strings.LastIndex(ln, ":")
		if i <= 0 {
			return nil, fmt.Errorf("coverage profile: %q", ln)
		}
		f := strings.Fields(ln[i+1:])
		if len(f) < 3 {
			return nil, fmt.Errorf("coverage profile: %q", ln)
		}
		pos := strings.SplitN(f[0], ",", 2)
		if len(pos) != 2 {
			return nil, fmt.Errorf("coverage profile: %q", ln)
		}
		n, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, fmt.Errorf("coverage profile: %q", ln)
		}
		parsePos := func(s string) (int, int, error) {
			lc := strings.SplitN(s, ".", 2)
			if len(lc) != 2 {
				return 0, 0, fmt.Errorf("coverage profile: %q", ln)
			}
			l, err1 := strconv.Atoi(lc[0])
			c, err2 := strconv.Atoi(lc[1])
			if err1 != nil || err2 != nil {
				return 0, 0, fmt.Errorf("coverage profile: %q", ln)
			}
			return l, c, nil
		}
		sl, _, err := parsePos(pos[0])
		if err != nil {
			return nil, err
		}
		el, ec, err := parsePos(pos[1])
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block{file: ln[:i], sl: sl, el: el, ec: ec, count: n})
	}
	exec := map[string]map[int]bool{}
	cov := map[string]map[int]bool{}
	for _, b := range blocks {
		last := b.el
		if b.ec == 1 {
			last-- // the block ends at the start of line EL: line EL-1 is the last
		}
		for l := b.sl; l <= last; l++ {
			if exec[b.file] == nil {
				exec[b.file] = map[int]bool{}
			}
			if cov[b.file] == nil {
				cov[b.file] = map[int]bool{}
			}
			exec[b.file][l] = true
			c := b.count > 0
			prev, seen := cov[b.file][l]
			cov[b.file][l] = (!seen || prev) && c
		}
	}
	out := map[string]map[int]bool{}
	for f, lines := range exec {
		out[f] = map[int]bool{}
		for l := range lines {
			out[f][l] = cov[f][l]
		}
	}
	return out, nil
}

// parseIstanbulCover reads an istanbul coverage JSON (what Vitest writes as
// coverage-final.json) keyed by absolute file path. Executable lines are the
// start lines of statements; a line is covered only when every statement
// starting on it has a hit count > 0 (a multi-line statement counts only on
// its first line).
func parseIstanbulCover(data []byte, wt string) (map[string]map[int]bool, error) {
	var doc map[string]struct {
		StatementMap map[string]struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
		} `json:"statementMap"`
		S map[string]int `json:"s"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("istanbul coverage: %w", err)
	}
	out := map[string]map[int]bool{}
	for p, f := range doc {
		rel, ok := treeRel(wt, p)
		if !ok {
			continue
		}
		if out[rel] == nil {
			out[rel] = map[int]bool{}
		}
		for id, st := range f.StatementMap {
			line := st.Start.Line
			c := f.S[id] > 0
			prev, seen := out[rel][line]
			out[rel][line] = (!seen || prev) && c
		}
	}
	return out, nil
}

// parseCoveragePyJSON reads a coverage.py JSON report (pytest-cov
// --cov-report=json). Executable lines are the union of executed_lines and
// missing_lines; covered lines are the executed ones.
func parseCoveragePyJSON(data []byte, wt string) (map[string]map[int]bool, error) {
	var doc struct {
		Files map[string]struct {
			ExecutedLines []int `json:"executed_lines"`
			MissingLines  []int `json:"missing_lines"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("coverage.py JSON: %w", err)
	}
	out := map[string]map[int]bool{}
	for p, f := range doc.Files {
		rel, ok := treeRel(wt, p)
		if !ok {
			continue
		}
		if out[rel] == nil {
			out[rel] = map[int]bool{}
		}
		for _, l := range f.MissingLines {
			out[rel][l] = false
		}
		for _, l := range f.ExecutedLines {
			out[rel][l] = true
		}
	}
	return out, nil
}

// mapProfileFile maps a coverage profile file name (a Go import path) onto a
// repo-relative path through the import-path -> repo-dir table.
func mapProfileFile(f string, ipToRel map[string]string) (string, bool) {
	bestIP, bestRel := "", ""
	for ip, rel := range ipToRel {
		if (f == ip || strings.HasPrefix(f, ip+"/")) && len(ip) >= len(bestIP) {
			bestIP, bestRel = ip, rel
		}
	}
	if bestIP == "" {
		return "", false
	}
	return path.Join(bestRel, strings.TrimPrefix(strings.TrimPrefix(f, bestIP), "/")), true
}
