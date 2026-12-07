// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type vitestAdapter struct{}

var vitestFileRe = regexp.MustCompile(`\.(test|spec)\.[cm]?[jt]sx?$`)

func (vitestAdapter) name() string         { return "vitest" }
func (vitestAdapter) owns(p string) bool   { return vitestFileRe.MatchString(filepath.Base(p)) }
func (vitestAdapter) unit(p string) string { return p }
func (vitestAdapter) scope(_ context.Context, _ *runCtx, unit string) []string {
	return []string{unit}
}

func (vitestAdapter) parse(ctx context.Context, rc *runCtx, path string, src []byte) (parsed, error) {
	return parseWithScript(ctx, rc, "scripts/tsparse.cjs", "node", nil, path, src)
}

// vitestCoverageAvailable: the js root's node_modules has the Vitest v8
// coverage provider. Without it the coverage run is "not measured", never a
// failed run.
func vitestCoverageAvailable(rc *runCtx) bool {
	return fileExists(filepath.Join(rc.jsRoot(), "node_modules", "@vitest", "coverage-v8", "package.json"))
}

// cover runs the target test files with the v8 coverage provider at head.
// --coverage.include names every changed TS/JS production file (relative to
// the js root): Vitest 4/5 report only loaded files without it. The report
// is a plain file under rc.iso.tmp, read back as istanbul JSON. Its keys are
// matched only against the fixed trusted set (clone-relative and the two
// absolute forms).
func (v vitestAdapter) cover(ctx context.Context, rc *runCtx, units, _ []string, prod map[string][]int) (coverResult, error) {
	if !vitestCoverageAvailable(rc) {
		return coverResult{Reason: "@vitest/coverage-v8 is not installed"}, nil
	}
	entry := filepath.Join(rc.jsRoot(), "node_modules", "vitest", "vitest.mjs")
	if _, err := os.Stat(entry); err != nil {
		return coverResult{Reason: "vitest coverage runner is not installed; pass --link node_modules[=SRC]"}, nil
	}
	var files []string
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			continue // test file absent in this tree
		}
		rel, _ := filepath.Rel(rc.jsRoot(), filepath.Join(rc.wt, u))
		files = append(files, filepath.ToSlash(rel))
	}
	if len(files) == 0 {
		return coverResult{Reason: "no test file of the targets is present in the tree"}, nil
	}
	dir := filepath.Join(rc.iso.tmp, "vitest-cov")
	args := []string{entry, "run", "--coverage.enabled", "--coverage.provider=v8", "--coverage.reporter=json",
		"--coverage.reportsDirectory=" + dir}
	for _, p := range sortedFiles(prod) {
		rel, _ := filepath.Rel(rc.jsRoot(), filepath.Join(rc.wt, p))
		args = append(args, "--coverage.include="+filepath.ToSlash(rel))
	}
	args = append(args, "--no-color")
	args = append(args, rc.opt.vitestArgs...)
	args = append(args, files...)
	cmd := "node " + strings.Join(args, " ")
	pr, err := rc.exec(ctx, rc.jsRoot(), "node", args...)
	if err != nil {
		return coverResult{Cmd: cmd}, err
	}
	if pr.Exit != 0 {
		return coverResult{Reason: fmt.Sprintf("vitest failed under coverage (exit %d)", pr.Exit), Cmd: cmd}, nil
	}
	expected := map[string]string{}
	for p := range prod {
		pathFilter(cloneCoverKeys(rc, p), p, expected)
	}
	filter := coverFilter{keys: expected, lines: prod}
	lines, perr := readAndParseReport(ctx, filepath.Join(dir, "coverage-final.json"), rc.iso.tmp, func(pctx context.Context, data []byte) (map[string]map[int]bool, error) {
		return parseIstanbulCover(pctx, data, filter)
	})
	if perr != nil {
		if ctx.Err() != nil {
			return coverResult{Cmd: cmd}, ctx.Err()
		}
		return coverResult{Reason: perr.Error(), Cmd: cmd}, nil
	}
	return coverResult{Lines: lines, Cmd: cmd}, nil
}

type vitestReport struct {
	TestResults []struct {
		Name             string `json:"name"`
		Status           string `json:"status"`
		Message          string `json:"message"`
		AssertionResults []struct {
			AncestorTitles  []string `json:"ancestorTitles"`
			Title           string   `json:"title"`
			Status          string   `json:"status"`
			FailureMessages []string `json:"failureMessages"`
		} `json:"assertionResults"`
	} `json:"testResults"`
}

func (v vitestAdapter) run(ctx context.Context, rc *runCtx, units []string, _ []string) (runResult, error) {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	entry := filepath.Join(rc.jsRoot(), "node_modules", "vitest", "vitest.mjs")
	if _, err := os.Stat(entry); err != nil {
		return res, fmt.Errorf("vitest not found at %s: pass --link node_modules[=SRC]", entry)
	}
	var files []string
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			res.UnitErr[u] = "test file absent in this variant"
			continue
		}
		rel, _ := filepath.Rel(rc.jsRoot(), filepath.Join(rc.wt, u))
		files = append(files, rel)
	}
	if len(files) == 0 {
		return res, nil
	}
	args := []string{entry, "run", "--reporter=json", "--outputFile=" + reportPath, "--includeTaskLocation", "--no-color"}
	args = append(args, rc.opt.vitestArgs...)
	args = append(args, files...)
	res.Cmd = "node " + strings.Join(args, " ")
	pr, err := rc.execReport(ctx, rc.jsRoot(), true, "node", args...)
	if err != nil {
		return res, err
	}
	var rep vitestReport
	if rerr := oneJSONDoc(pr, &rep); rerr != nil {
		msg := "vitest JSON report: " + rerr.Error() + ": " + tail(string(pr.Stdout)+string(pr.Stderr), 25)
		if pr.TimedOut {
			msg = "timeout: " + msg
		}
		for _, u := range units {
			res.UnitErr[u] = msg
		}
		return res, nil
	}
	for _, tr := range rep.TestResults {
		u, _ := filepath.Rel(rc.wt, tr.Name)
		if strings.HasPrefix(u, "..") { // realpath vs symlinked tmp
			if r2, e := filepath.EvalSymlinks(rc.wt); e == nil {
				u, _ = filepath.Rel(r2, tr.Name)
			}
		}
		if tr.Status == "failed" && len(tr.AssertionResults) == 0 {
			res.UnitErr[u] = "collection error: " + tail(tr.Message, 20)
			continue
		}
		seen := map[string]int{}
		for _, a := range tr.AssertionResults {
			name := strings.Join(append(append([]string{}, a.AncestorTitles...), a.Title), " > ")
			seen[name]++
			if seen[name] > 1 {
				name = fmt.Sprintf("%s #%d", name, seen[name])
			}
			o := oPass
			switch a.Status {
			case "failed":
				o = oFail
			case "skipped", "pending", "todo", "disabled":
				o = oSkip
			}
			res.Tests[key(u, name)] = tres{O: o, Msg: tail(strings.Join(a.FailureMessages, "\n"), 30)}
		}
	}
	return res, nil
}
