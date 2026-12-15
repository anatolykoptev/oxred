// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type pytestAdapter struct{}

func (pytestAdapter) name() string { return "pytest" }
func (pytestAdapter) owns(p string) bool {
	b := filepath.Base(p)
	return strings.HasSuffix(b, ".py") && (strings.HasPrefix(b, "test_") || strings.HasSuffix(b, "_test.py"))
}
func (pytestAdapter) unit(p string) string { return p }
func (pytestAdapter) scope(_ context.Context, _ *runCtx, unit string) []string {
	return []string{unit}
}

func (pytestAdapter) parse(ctx context.Context, rc *runCtx, path string, src []byte) (parsed, error) {
	return parseWithScript(ctx, rc, "scripts/pyparse.py", "python3", []string{"-I"}, path, src)
}

type junitCase struct {
	Classname string `xml:"classname,attr"`
	Name      string `xml:"name,attr"`
	Failure   *struct {
		Message string `xml:"message,attr"`
		Text    string `xml:",chardata"`
	} `xml:"failure"`
	Error *struct {
		Message string `xml:"message,attr"`
		Text    string `xml:",chardata"`
	} `xml:"error"`
	Skipped *struct {
		Message string `xml:"message,attr"`
	} `xml:"skipped"`
}

type junitDoc struct {
	Cases []junitCase `xml:"testsuite>testcase"`
}

var paramSuffix = regexp.MustCompile(`\[.*\]$`)

// pytestImportMiss: the module a pytest error names as missing when
// collection or a conftest fails on an import. The capture is the strict
// identifier regex, so the reason built from it quotes the module and the
// interpreter only, never other output.
var pytestImportMiss = regexp.MustCompile(`(?:ModuleNotFoundError|ImportError)[^\n]*?No module named ['"]([A-Za-z_][A-Za-z0-9_.]*)['"]`)

// missingPyModule returns the module msg says is missing, or "".
func missingPyModule(msg string) string {
	if m := pytestImportMiss.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}

// headHasPyModule reports whether top is a project module: the head tree
// has a path <top>.py, or any path under <top>/, at the repository root.
// Whole names only: pkg does not match pkg_extras. src/ and other roots
// are out of scope.
func headHasPyModule(index map[string]idxEntry, top string) bool {
	file, dir := top+".py", top+"/"
	for p := range index {
		if p == file || strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}

// pytestImportReason is the fixed reason for a head failure where pytest
// cannot import the environment: it names the interpreter used and the
// missing module, and nothing else from the runner output.
func pytestImportReason(mod, interpreter string) string {
	return fmt.Sprintf("pytest at head fails on a missing import: module %q is not importable with interpreter %s (an environment failure, not a test failure)", mod, interpreter)
}

// pytestIDs builds the pytest test ids for units and only: "file::name" per
// key when only != nil, the file itself otherwise. present names the units
// that exist in the tree. Both the run and the coverage run build their ids
// here, so a coverage run addresses exactly what the run addressed.
func pytestIDs(rc *runCtx, units, only []string) (ids []string, present map[string]bool) {
	present = map[string]bool{}
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			continue
		}
		present[u] = true
	}
	if only != nil {
		for _, k := range only {
			u, n := splitKey(k)
			if present[u] {
				ids = append(ids, u+"::"+n)
			}
		}
	} else {
		for u := range present {
			ids = append(ids, u)
		}
	}
	return ids, present
}

func (pytestAdapter) run(ctx context.Context, rc *runCtx, units []string, only []string) (runResult, error) {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	ids, present := pytestIDs(rc, units, only)
	for _, u := range units {
		if !present[u] {
			res.UnitErr[u] = "test file absent in this variant"
		}
	}
	if len(ids) == 0 {
		return res, nil
	}
	args := []string{"-m", "pytest", "-p", "no:cacheprovider", "-q", "--junitxml=" + reportPath, "-o", "junit_family=xunit2"}
	args = append(args, ids...)
	res.Cmd = rc.python() + " " + strings.Join(args, " ")
	pr, err := rc.execTest(ctx, rc.wt, true, rc.python(), args...)
	if err != nil {
		return res, err
	}
	var doc junitDoc
	if rerr := oneXMLDoc(pr, &doc); rerr != nil {
		for u := range present {
			res.UnitErr[u] = "pytest junit report: " + rerr.Error() + ": " + tail(string(pr.Stdout)+string(pr.Stderr), 25)
		}
		return res, nil
	}
	dotted := map[string]string{}
	for u := range present {
		dotted[strings.ReplaceAll(strings.TrimSuffix(u, ".py"), "/", ".")] = u
	}
	for _, c := range doc.Cases {
		if c.Classname == "" { // collection error: name is the dotted module
			if u, ok := dotted[c.Name]; ok && c.Error != nil {
				res.UnitErr[u] = "collection error: " + tail(c.Error.Message+"\n"+c.Error.Text, 20)
			}
			continue
		}
		u, class := "", ""
		for d, f := range dotted {
			if c.Classname == d {
				u = f
			} else if strings.HasPrefix(c.Classname, d+".") {
				u, class = f, strings.TrimPrefix(c.Classname, d+".")
			}
		}
		if u == "" {
			continue
		}
		name := paramSuffix.ReplaceAllString(c.Name, "")
		if class != "" {
			name = class + "::" + name
		}
		k := key(u, name)
		t := tres{O: oPass}
		switch {
		case c.Failure != nil:
			t = tres{O: oFail, Msg: tail(c.Failure.Message+"\n"+c.Failure.Text, 30)}
		case c.Error != nil:
			t = tres{O: oError, Msg: "setup error: " + tail(c.Error.Message+"\n"+c.Error.Text, 20)}
		case c.Skipped != nil:
			t = tres{O: oSkip, Msg: c.Skipped.Message}
		}
		prev, seen := res.Tests[k] // parametrized: fail > error > pass > skip
		if !seen || rank(t.O) > rank(prev.O) {
			res.Tests[k] = t
		}
	}
	return res, nil
}

func rank(o outcome) int {
	return map[outcome]int{oSkip: 1, oPass: 2, oError: 3, oFail: 4}[o]
}

// pytestCovInstalled: pytest_cov imports with the chosen interpreter.
func pytestCovInstalled(ctx context.Context, rc *runCtx) (bool, error) {
	pr, err := rc.exec(ctx, rc.out, rc.python(), "-I", "-c", "import importlib.util,sys; sys.exit(0 if importlib.util.find_spec('pytest_cov') else 1)")
	if err != nil {
		return false, err
	}
	return pr.Exit == 0, nil
}

// cover runs the target test ids with pytest-cov at head, --cov=. from the
// clone root. oxred writes the rcfile into rc.out (readable, not writable
// from the sandbox; head's own coverage config cannot steer the run), so the
// data file and the JSON report land under rc.iso.tmp. relative_files makes
// the pinned pytest-cov write clone-relative keys; the parser still accepts
// only the fixed trusted key set (relative and the two absolute forms).
func (pytestAdapter) cover(ctx context.Context, rc *runCtx, units, only []string, prod map[string][]int) (coverResult, error) {
	ok, err := pytestCovInstalled(ctx, rc)
	if err != nil {
		return coverResult{}, err
	}
	if !ok {
		return coverResult{Reason: "pytest-cov is not installed"}, nil
	}
	ids, _ := pytestIDs(rc, units, only)
	if len(ids) == 0 {
		return coverResult{Reason: "no test id of the targets is present in the tree"}, nil
	}
	cfg := filepath.Join(rc.out, "oxred.coveragerc")
	rcfile := "[run]\ndata_file = " + filepath.Join(rc.iso.tmp, "oxred.coverage") + "\nbranch = False\nrelative_files = True\n"
	if err := os.WriteFile(cfg, []byte(rcfile), 0o644); err != nil {
		return coverResult{}, err
	}
	jsonPath := filepath.Join(rc.iso.tmp, "oxred-cov.json")
	args := []string{"-m", "pytest", "-p", "no:cacheprovider", "-q", "--cov=.", "--cov-config=" + cfg, "--cov-report=json:" + jsonPath}
	args = append(args, ids...)
	cmd := rc.python() + " " + strings.Join(args, " ")
	pr, err := rc.execTest(ctx, rc.wt, false, rc.python(), args...)
	if err != nil {
		return coverResult{Cmd: cmd}, err
	}
	if pr.Exit != 0 {
		return coverResult{Reason: "pytest failed under coverage (exit " + strconv.Itoa(pr.Exit) + ")", Cmd: cmd}, nil
	}
	expected := map[string]string{}
	for p := range prod {
		pathFilter(cloneCoverKeys(rc, p), p, expected)
	}
	filter := coverFilter{keys: expected, lines: prod}
	lines, perr := readAndParseReport(ctx, jsonPath, rc.iso.tmp, func(pctx context.Context, data []byte) (map[string]map[int]bool, error) {
		return parseCoveragePyJSON(pctx, data, filter)
	})
	if perr != nil {
		if ctx.Err() != nil {
			return coverResult{Cmd: cmd}, ctx.Err()
		}
		return coverResult{Reason: perr.Error(), Cmd: cmd}, nil
	}
	return coverResult{Lines: lines, Cmd: cmd}, nil
}
