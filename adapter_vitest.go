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

// jsModuleMiss and jsTsconfigMiss: the collection errors vitest/vite print when
// a dependency or a tsconfig it extends cannot be resolved. Captures are
// strict, so a reason built from them quotes the package name only.
var (
	jsModuleMiss   = regexp.MustCompile(`(?:Failed to resolve import|Cannot find (?:module|package)) ['"]([@A-Za-z0-9._/$~#:-]+)['"]`)
	jsTsconfigMiss = regexp.MustCompile(`Tsconfig not found`)
)

// jsPackageName is the npm package a bare import specifier names ("" for a
// relative, absolute, alias ($lib, ~/, #x, @/x) or builtin specifier: those
// are project paths or runtime features, never a missing dependency).
func jsPackageName(spec string) string {
	if spec == "" || strings.ContainsAny(spec[:1], "./$~#") || strings.HasPrefix(spec, "@/") || strings.Contains(spec, ":") {
		return ""
	}
	parts := strings.Split(spec, "/")
	if strings.HasPrefix(spec, "@") {
		if len(parts) < 2 {
			return ""
		}
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// vitestEnvReason decides whether a vitest collection error of unit msg is an
// environment failure: a dependency (or the tsconfig of one) that cannot be
// resolved because the clone lacks the node_modules of the test's package. It
// returns the fixed reason (package name and --link hint only, never runner
// output), or "" when the failure is the code's own (a relative import, an
// alias, a package that is installed, a tsconfig error with every
// node_modules present).
// Mutation: make this return "" and TestVitestMissingDepsInconclusive and
// TestVitestWorkspacePackageLink fail by assertion (HEAD_FAILS).
func vitestEnvReason(rc *runCtx, unit, msg string) string {
	// chain: the dirs from the test file's own up to the repo root; each with
	// a package.json in the clone is a package that resolves from its own
	// node_modules (pnpm workspaces keep one per package).
	var chain []string
	for d := filepath.Dir(unit); ; d = filepath.Dir(d) {
		chain = append(chain, d)
		if d == "." || d == "/" {
			break
		}
	}
	pkg, tsconfig := "", false
	if m := jsModuleMiss.FindStringSubmatch(msg); m != nil {
		if pkg = jsPackageName(m[1]); pkg == "" {
			return ""
		}
	} else if jsTsconfigMiss.MatchString(msg) {
		tsconfig = true
	} else {
		return ""
	}
	var missing []string // package dirs whose node_modules the clone lacks
	for _, d := range chain {
		if !fileExists(filepath.Join(rc.wt, d, "package.json")) {
			continue
		}
		if !dirExists(filepath.Join(rc.wt, d, "node_modules")) {
			missing = append(missing, d)
		}
		if pkg != "" && dirExists(filepath.Join(rc.wt, d, "node_modules", filepath.FromSlash(pkg))) {
			return "" // installed in the clone: not an environment gap
		}
	}
	if tsconfig && len(missing) == 0 {
		return ""
	}
	what := "a tsconfig it extends"
	if pkg != "" {
		what = fmt.Sprintf("package %q", pkg)
	}
	hint := "install the dependencies and pass --link node_modules[=SRC]"
	if len(missing) > 0 {
		var links []string
		for _, d := range missing {
			name := "node_modules"
			if d != "." {
				name = d + "/node_modules"
			}
			src := ""
			if dirExists(filepath.Join(rc.repo, d, "node_modules")) {
				src = "[=SRC]"
			}
			links = append(links, "--link "+name+src)
		}
		hint = "the clone has no node_modules for " + strings.Join(missing, ", ") + ": pass " + strings.Join(links, " ")
	}
	return fmt.Sprintf("vitest at head cannot resolve %s in the clone (an environment failure, not a test failure): %s", what, hint)
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
