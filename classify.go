// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"regexp"
	"strings"
)

// File roles. prod files are reverted; test-side and kept files default to head.
// See runnerCfgs for runner overrides and dependencyRevert for the optional
// retry with merge-base Go dependencies.
const (
	roleProd = "prod"
	roleTest = "test"
	roleKept = "kept"
)

var (
	testDirSegments = map[string]bool{
		"test": true, "tests": true, "__tests__": true, "__mocks__": true, "__snapshots__": true,
		"testdata": true, "fixtures": true, "fixture": true, "golden": true, "goldens": true, "e2e": true,
	}
	// Rust `tests.rs` / `*_tests.rs` are test files by name alone: classification is path-only and the usual layout declares the test module in the parent file (`#[cfg(test)] mod tests;`), so the file itself carries no marker to read — a production module with such a name, when it is the only changed file, reads NO_PROD_CHANGE, not NO_TESTS.
	testFileRe = regexp.MustCompile(`(Tests?\.(swift|kt|java|cs)$)|(_test\.(go|rs|dart)$)|(_tests\.rs$)|(^tests\.rs$)|(_spec\.rb$)|(Test\.php$)|(_test\.go$)|(^test_.*\.py$)|(_test\.py$)|(^conftest\.py$)|(\.(test|spec)\.[cm]?[jt]sx?$)|(\.snap$)|(\.golden$)`)
	keptNames  = map[string]bool{
		"go.mod": true, "go.sum": true, "go.work": true, "go.work.sum": true,
		"package.json": true, "pnpm-lock.yaml": true, "package-lock.json": true, "yarn.lock": true,
		"bun.lock": true, "bun.lockb": true, "pnpm-workspace.yaml": true, ".npmrc": true,
		"pyproject.toml": true, "setup.py": true, "setup.cfg": true, "uv.lock": true, "poetry.lock": true,
		"Pipfile": true, "Pipfile.lock": true, "Cargo.toml": true, "Cargo.lock": true, "Package.swift": true,
		"Package.resolved": true, "LICENSE": true, ".gitignore": true, ".gitattributes": true,
		"Makefile": true, "Dockerfile": true, ".golangci.yml": true, ".golangci.yaml": true,
	}
	keptExt = map[string]bool{".md": true, ".mdx": true, ".txt": true, ".rst": true}
	codeExt = map[string]string{
		".go": "go", ".ts": "ts", ".tsx": "ts", ".js": "ts", ".jsx": "ts", ".mjs": "ts", ".cjs": "ts",
		".mts": "ts", ".cts": "ts", ".py": "py", ".rs": "rust",
	}
	unsupportedTestExt = map[string]bool{".swift": true, ".kt": true, ".java": true, ".rb": true, ".php": true, ".cs": true, ".dart": true}
)

func inTestDir(path string) bool {
	for _, seg := range strings.Split(filepath.Dir(path), "/") {
		if testDirSegments[strings.ToLower(seg)] || strings.HasSuffix(seg, "Tests") {
			return true
		}
	}
	return false
}

func classify(path string) string {
	base := filepath.Base(path)
	if rc := runnerConfigFor(path); rc != nil {
		return rc.role
	}
	if testFileRe.MatchString(base) || inTestDir(path) {
		return roleTest
	}
	if keptNames[base] || keptExt[filepath.Ext(base)] || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt") ||
		strings.HasPrefix(path, ".github/") || strings.HasPrefix(path, "docs/") || strings.HasPrefix(base, "tsconfig") {
		return roleKept
	}
	return roleProd
}

// codeLang is the language family of a source file ("go", "ts", "py" or "").
func codeLang(path string) string { return codeExt[filepath.Ext(path)] }

// testAdapterFor names the adapter owning a test file, "" when it is a
// test-side support file, "unsupported" for test files in other languages.
func testAdapterFor(path string) string {
	base := filepath.Base(path)
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return "go"
	case regexp.MustCompile(`\.(test|spec)\.[cm]?[jt]sx?$`).MatchString(base):
		return "vitest"
	case strings.HasSuffix(base, ".py") && (strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")):
		return "pytest"
	case strings.HasSuffix(base, ".rs") && classify(path) == roleTest:
		return "rust"
	case unsupportedTestExt[filepath.Ext(base)] && classify(path) == roleTest:
		return "unsupported"
	}
	return ""
}

// runnerConfig is the one table of files a test runner reads. It drives the
// file role, the revert variants (base: the base version is used in every
// revert, so a change cannot steer the gate through config: dependencies
// come from the linked install, not the manifest) and the detector (gate:
// changed lines that can exclude, alias or stub tests make
// runner_config_changed, which --fail-on gates by default; other changes are
// the review-only runner_config_touched).
//
// Kept at head: go.mod/go.work (module graph: a new dependency must resolve)
// and conftest.py / vitest setup files (new tests need their new fixtures);
// their risky lines still gate. Makefile is not here: oxred runs the
// runners directly and never reads it.
type runnerConfig struct {
	name    *regexp.Regexp // matched against the base name
	role    string
	base    bool           // use the base version in revert variants
	gate    *regexp.Regexp // a changed line that gates (nil: every change gates)
	section *regexp.Regexp // ini/toml: every changed line in a matching section gates
}

var (
	pyCfgGate  = regexp.MustCompile(`\b(addopts|testpaths|python_files|python_classes|python_functions|plugins|required_plugins|norecursedirs|confcutdir|rootdir|pythonpath|usefixtures|filterwarnings|xfail_strict|collect_ignore\w*|omit|source)\b|(^|\s)-p\s`)
	pyCfgSect  = regexp.MustCompile(`^\s*\[(pytest|tool:pytest|tool\.pytest[\w.]*|coverage[\w:.]*|tool\.coverage[\w.]*|testenv[\w:-]*)\]`)
	runnerCfgs = []runnerConfig{
		{name: regexp.MustCompile(`^(pytest\.ini|tox\.ini|\.coveragerc)$`), role: roleTest, base: true},
		{name: regexp.MustCompile(`^(setup\.cfg|pyproject\.toml)$`), role: roleKept, base: true, gate: pyCfgGate, section: pyCfgSect},
		{name: regexp.MustCompile(`^conftest\.py$`), role: roleTest, gate: regexp.MustCompile(`\bdef\s+pytest_\w+|\bpytest_plugins\b|\bcollect_ignore\w*\b|\bsys\.modules\[|\bbuiltins\.`)},
		{name: regexp.MustCompile(`^package\.json$`), role: roleKept, base: true, gate: regexp.MustCompile(`"(vitest|jest|test|pretest|posttest|type|imports|exports|main|module|browser)"\s*:`)},
		{name: regexp.MustCompile(`^(vitest|jest|vite|playwright)\.(config|workspace)\.[cm]?[jt]s$`), role: roleTest, base: true},
		{name: regexp.MustCompile(`^(vitest|jest)\.setup\.[cm]?[jt]s$|^setupTests\.[cm]?[jt]s$`), role: roleTest},
		{name: regexp.MustCompile(`^tsconfig[\w.-]*\.json$`), role: roleKept, base: true, gate: regexp.MustCompile(`"(paths|baseUrl|rootDirs|types)"\s*:`)},
		{name: regexp.MustCompile(`^go\.mod$`), role: roleKept, gate: regexp.MustCompile(`^\s*(replace\b|toolchain\b|godebug\b)|=>`)},
		{name: regexp.MustCompile(`^go\.work$`), role: roleKept},
	}
)

func runnerConfigFor(path string) *runnerConfig {
	b := filepath.Base(path)
	for i := range runnerCfgs {
		if runnerCfgs[i].name.MatchString(b) {
			return &runnerCfgs[i]
		}
	}
	return nil
}
