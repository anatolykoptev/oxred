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

// vitestMissingFix says how to give the clone a vitest: link one, or replace
// the source of the --link that was passed and lacks it.
func vitestMissingFix(rc *runCtx) string {
	d := filepath.ToSlash(filepath.Clean(rc.opt.jsRoot))
	name := nodeModulesName(d)
	if rc.linksNodeModules(d) {
		return "the source of your --link " + name + " lacks vitest: replace it with an install that has it"
	}
	return "pass --link " + name + "[=SRC] naming an install that has vitest"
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
	pr, err := rc.execTest(ctx, rc.jsRoot(), false, "node", args...)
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
		return res, &envGapError{reason: "vitest is not installed in the clone (an environment failure, not a test failure): " + vitestMissingFix(rc), brief: briefVitest}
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
	pr, err := rc.execTest(ctx, rc.jsRoot(), true, "node", args...)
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
	jsTsconfigMiss = regexp.MustCompile(`Failed to load tsconfig '([^']+)': Tsconfig not found`)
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

// vitestChain: the dirs from the test file's own up to the repo root; each
// with a package.json in the clone is a package that resolves from its own
// node_modules (pnpm workspaces keep one per package).
func vitestChain(unit string) []string {
	var chain []string
	for d := filepath.Dir(unit); ; d = filepath.Dir(d) {
		chain = append(chain, d)
		if d == "." || d == "/" {
			break
		}
	}
	return chain
}

// vitestAliasHint: for a head failure that stays HEAD_FAILS, a hint when it
// is an alias-style tsconfig target ($app/tsconfig) and the clone has no
// node_modules for a package on the test's path while the caller's checkout
// does. It is only a hint: an alias names no package, so there is no evidence
// the missing link is the cause (a mistyped alias fails the same way).
// Returns "" otherwise.
func vitestAliasHint(rc *runCtx, unit, msg string) string {
	m := jsTsconfigMiss.FindStringSubmatch(msg)
	if m == nil || jsPackageName(m[1]) != "" || !(strings.ContainsAny(m[1][:1], "$~#") || strings.HasPrefix(m[1], "@/")) {
		return ""
	}
	var gaps []string
	for _, d := range vitestChain(unit) {
		if fileExists(filepath.Join(rc.wt, d, "package.json")) &&
			dirExists(filepath.Join(rc.repo, d, "node_modules")) && !dirExists(filepath.Join(rc.wt, d, "node_modules")) {
			gaps = append(gaps, "--link "+nodeModulesName(d)+"[=SRC]")
		}
	}
	if len(gaps) == 0 {
		return ""
	}
	return "; the alias tsconfig target " + fmt.Sprintf("%q", m[1]) + " cannot be resolved and the clone has no node_modules where the caller's checkout does: a missing link may be the cause (" + strings.Join(gaps, " ") + "), or the alias may be mistyped"
}

// vitestEnvReason decides whether one vitest collection error of unit is an
// environment failure: a dependency (or a tsconfig a package provides) that
// resolves in the caller's checkout but not in the clone, because the clone
// lacks that node_modules. It returns the fixed reason (package name and
// --link hint only, never runner output), or "" when the failure is the
// code's own: a relative or absolute tsconfig `extends`, an alias or relative
// import, a package the caller's checkout does not have either (mistyped or
// undeclared), a package already in the clone.
// Mutation: make this return "" and TestVitestMissingDepsInconclusive and
// TestVitestMissingTsconfigInconclusive fail by assertion (HEAD_FAILS);
// drop the caller-side check and TestVitestUndeclaredImportHeadFails fails.
func vitestEnvReason(rc *runCtx, unit, msg string) string {
	chain := vitestChain(unit)
	spec := ""
	tsconfig := false
	if m := jsModuleMiss.FindStringSubmatch(msg); m != nil {
		spec = m[1]
		if jsPackageName(spec) == "" {
			return ""
		}
	} else if m := jsTsconfigMiss.FindStringSubmatch(msg); m != nil {
		spec = m[1]
		tsconfig = true
	} else {
		return ""
	}
	// A relative or absolute tsconfig `extends`, and an alias-style target
	// ($app/tsconfig), name no package the caller can be shown to resolve:
	// there is no positive evidence, so they stay HEAD_FAILS (an alias gets
	// a hint from vitestAliasHint).
	pkg := jsPackageName(spec)
	if pkg == "" {
		return ""
	}
	// resolves: the module's package dir, or the FULL tsconfig target as a
	// regular file (with the extensions tsconfig resolution tries), exists
	// under nm.
	resolves := func(nm string) bool {
		if !tsconfig {
			return dirExists(filepath.Join(nm, filepath.FromSlash(pkg)))
		}
		for _, c := range []string{spec, spec + ".json", spec + "/tsconfig.json"} {
			if regularFile(filepath.Join(nm, filepath.FromSlash(c))) {
				return true
			}
		}
		return false
	}
	var gaps []string // package dirs where the caller resolves it and the clone does not
	for _, d := range chain {
		if !fileExists(filepath.Join(rc.wt, d, "package.json")) {
			continue
		}
		cloneNM, callerNM := filepath.Join(rc.wt, d, "node_modules"), filepath.Join(rc.repo, d, "node_modules")
		if resolves(cloneNM) {
			return "" // resolves in the clone: not an environment gap
		}
		if resolves(callerNM) {
			gaps = append(gaps, d) // kept even when --link names it: the hint decides how to say it
		}
	}
	if len(gaps) == 0 {
		// the caller's checkout does not resolve it either (mistyped or
		// undeclared), or an alias with no gross gap: the code's own defect
		return ""
	}
	what := fmt.Sprintf("package %q", pkg)
	if tsconfig {
		what = fmt.Sprintf("tsconfig %q", spec)
	}
	var links []string
	for _, d := range gaps {
		name := nodeModulesName(d)
		if rc.linksNodeModules(d) {
			// the caller linked it already: the gap is in that link's source
			links = append(links, "replace the source of your --link "+name+" (it lacks this)")
			continue
		}
		links = append(links, "pass --link "+name+"[=SRC]")
	}
	return fmt.Sprintf("vitest at head cannot resolve %s in the clone (an environment failure, not a test failure): it resolves in the caller's checkout under %s but the clone lacks it: %s",
		what, strings.Join(gaps, ", "), strings.Join(links, "; "))
}

// nodeModulesName is the --link name of dir d's node_modules.
func nodeModulesName(d string) string {
	if d == "." {
		return "node_modules"
	}
	return d + "/node_modules"
}

// linksNodeModules: an explicit --link NAME[=SRC] already names d's
// node_modules, so a hint to pass it would repeat what the caller did.
func (rc *runCtx) linksNodeModules(d string) bool {
	for _, l := range rc.opt.links {
		if name, _, _ := strings.Cut(l, "="); filepath.ToSlash(filepath.Clean(name)) == nodeModulesName(d) {
			return true
		}
	}
	return false
}

// regularFile: a regular file (a directory of the same name is no config).
func regularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
