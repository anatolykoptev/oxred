// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// ---- B1: API-shape failures of dynamic languages ------------------------------

// Messages captured from the pinned runners (pytest 9.2.0 on CPython, vitest
// 5.1.2), not hand-typed: each must classify as an API-shape failure when the
// oracle says the change introduced the symbol, and as a behaviour failure
// when it did not.
func TestAPIShapeMessages(t *testing.T) {
	intro := shapeOracle{
		added:   map[string]bool{"NEWCONST": true, "nothere": true, "newm": true, "c": true, "g": true, "K": true, "run": true},
		sig:     map[string]bool{"f": true, "g": true},
		newMods: []string{"pkg/newmod", "src/newmod"},
		inBase:  func(string) bool { return false },
	}
	none := shapeOracle{added: map[string]bool{}, sig: map[string]bool{}, inBase: func(string) bool { return true }}
	for _, c := range []struct{ lang, msg string }{
		{"py", "AttributeError: module 'pkg.lib' has no attribute 'NEWCONST'"},
		{"py", "ImportError: cannot import name 'nothere' from 'pkg.lib' (/x/pkg/lib.py)"},
		{"py", "ModuleNotFoundError: No module named 'pkg.newmod'"},
		{"py", "AttributeError: 'C' object has no attribute 'newm'"},
		{"py", "TypeError: f() got an unexpected keyword argument 'c'"},
		{"py", "TypeError: f() got multiple values for argument 'a'"},
		{"py", "TypeError: f() takes from 1 to 2 positional arguments but 3 were given"},
		{"py", "TypeError: g() missing 1 required positional argument: 'a'"},
		{"py", "TypeError: g() takes 1 positional argument but 2 were given"},
		{"ts", "TypeError: __vite_ssr_import_1__.g is not a function"},
		{"ts", "TypeError: __vite_ssr_import_1__.K is not a constructor"},
		{"ts", "TypeError: __vite_ssr_import_1__.obj.run is not a function"},
		{"ts", "Error: Cannot find module '/src/newmod' imported from /x/src/m.test.ts"},
	} {
		if !apiShape(c.lang, c.msg, intro) {
			t.Errorf("not API-shape with the symbol introduced: %s", c.msg)
		}
		if apiShape(c.lang, c.msg, none) {
			t.Errorf("API-shape although the change introduced nothing: %s", c.msg)
		}
	}
	// the symbol is on an added line but exists elsewhere at the merge-base
	old := intro
	old.inBase = func(id string) bool { return id == "strip" }
	old.added = map[string]bool{"strip": true}
	if apiShape("py", "AttributeError: 'NoneType' object has no attribute 'strip'", old) {
		t.Error("strip exists at base: a behaviour failure, not API-shape")
	}
}

func TestPyAPIShapeBuildOnly(t *testing.T) {
	py := pyPython(t)
	t.Run("arity_range", func(t *testing.T) {
		f := newFixture(t, map[string]string{"lib.py": "def f(a, b=1):\n    return a + b\n"},
			map[string]string{
				"lib.py":            "def f(a, b=1, c=0):\n    return a + b + c\n",
				"tests/test_lib.py": "from lib import f\n\ndef test_three():\n    assert f(1, 2, 3) == 6\n",
			})
		expect(t, f.run("--python", py), "BUILD_ONLY", nil)
	})
	t.Run("new_module_imported_in_body", func(t *testing.T) {
		f := newFixture(t, map[string]string{"lib.py": "def g():\n    return 1\n"},
			map[string]string{
				"newmod.py":         "def h():\n    return 2\n",
				"tests/test_new.py": "def test_h():\n    import newmod\n    assert newmod.h() == 2\n",
			})
		expect(t, f.run("--python", py), "BUILD_ONLY", nil)
	})
}

func TestVitestNewSymbol(t *testing.T) {
	nm := nodeModules(t)
	pkg := "{\"type\":\"module\"}\n"
	// a new export read by the test: the base gives `expected undefined to be 5`
	t.Run("new_const", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/m.ts": "export function f(x: number): number {\n  return x\n}\n",
		}, map[string]string{
			"src/m.ts":      "export function f(x: number): number {\n  return x\n}\n\nexport const LIMIT = 5\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { LIMIT } from './m'\n\nit('limit', () => {\n  expect(LIMIT).toBe(5)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "BUILD_ONLY", nil)
	})
	// an existing declaration changed: the hunk is reverted, not kept
	t.Run("changed_const", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/m.ts": "export const LIMIT = 5\n",
		}, map[string]string{
			"src/m.ts":      "export const LIMIT = 10\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { LIMIT } from './m'\n\nit('limit', () => {\n  expect(LIMIT).toBe(10)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "RED", nil)
	})
}

// A pytest run that dies at head on a missing import (a conftest it cannot
// import) is an environment failure, never HEAD_FAILS: INCONCLUSIVE, with a
// reason naming the interpreter and the module only. Mutation: map the import
// error back to HEAD_FAILS and this fails by assertion.
func TestPytestMissingImportInconclusive(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "fakepython")
	const marker = "MK-7c4f19-marker"
	script := "#!/bin/sh\n" +
		"echo '" + marker + "'\n" +
		"echo \"ImportError while loading conftest 'conftest.py'.\" >&2\n" +
		"echo \"ModuleNotFoundError: No module named 'psycopg'\" >&2\n" +
		"exit 4\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":            "def f(x):\n    return abs(x)\n",
			"tests/test_lib.py": "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
		})
	r := f.run("--python", stub)
	expect(t, r, "INCONCLUSIVE", map[string]string{"test_abs": vInconclusive})
	if r.ExitCode != 19 {
		t.Errorf("exit %d, want 19", r.ExitCode)
	}
	if len(r.Tests) != 1 {
		t.Fatalf("want one test report, got %d", len(r.Tests))
	}
	reason := r.Tests[0].Reason
	for _, want := range []string{"psycopg", stub} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason %q does not name %q", reason, want)
		}
	}
	if strings.Contains(reason, marker) {
		t.Errorf("reason %q quotes the runner output (planted marker)", reason)
	}
}

// ---- B2: regression and --fail-on ----------------------------------------------

func TestFailOn(t *testing.T) {
	py := pyPython(t)
	mk := func(t *testing.T) *fixture {
		return newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
			map[string]string{
				"lib.py":            "def f(x):\n    return abs(x)\n",
				"pytest.ini":        "[pytest]\naddopts = -p no:warnings\n",
				"tests/test_lib.py": "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
			})
	}
	t.Run("default_gates_runner_config", func(t *testing.T) {
		r := mk(t).run("--python", py)
		expect(t, r, "FLAGGED", nil, "runner_config_changed")
		if r.ExitCode != 18 {
			t.Errorf("exit %d, want 18", r.ExitCode)
		}
	})
	t.Run("none", func(t *testing.T) {
		expect(t, mk(t).run("--python", py, "--fail-on", "none"), "RED", nil, "runner_config_changed")
	})
	t.Run("unknown_detector_is_usage", func(t *testing.T) {
		var so, se bytes.Buffer
		if code := realMain([]string{"--base", "a", "--head", "b", "--fail-on", "runner_confg_changed"}, &so, &se); code != 2 {
			t.Errorf("exit %d, want 2 (USAGE): %s", code, se.String())
		}
	})
}

// ---- field classes ------------------------------------------------------------

// The old method needs the removed field, and the test needs the new one.
// Only Other reverts cleanly. The branch can still be mutated at head.
func TestGoNewFieldLineMutant(t *testing.T) {
	const base = "package fx\n\ntype Config struct{ Old bool }\nfunc (c Config) Value() int { if c.Old { return 1 }; return 0 }\nfunc Other() int { return 1 }\n"
	const head = `package fx

type Config struct{ Enabled bool }
func (c Config) Value() int {
	if c.Enabled {
		return 2
	}
	return 0
}
func Other() int { return 2 }
`
	for _, tc := range []struct{ check, want string }{
		{"got != 2", vRed},
		{"got < 0", vInconclusive},
	} {
		f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": base}, map[string]string{
			"m.go": head,
			"m_test.go": `package fx
import "testing"
func TestValue(t *testing.T) {
	got := (Config{Enabled: true}).Value()
	if ` + tc.check + ` { t.Fatal(got) }
}
`,
		})
		r := f.run()
		expect(t, r, tc.want, map[string]string{"TestValue": tc.want})
		if tc.want == vRed {
			if !strings.Contains(r.Reason, "line mutation") || len(r.NotGuarding) != 0 {
				t.Errorf("unexpected RED summary: %s %v", r.Reason, r.NotGuarding)
			}
			if len(r.Tests) != 1 || !strings.HasPrefix(r.Tests[0].Variant, "line_mutant m.go:5 condition-negation/negate-condition") {
				t.Errorf("missing deciding branch mutant: %+v", r.Tests)
			}
		} else if r.ReasonClass != classRevertBuild || r.LineMutants == nil || r.LineMutants.Survived == 0 {
			t.Errorf("want revert_build with survivors, got %s %+v", r.ReasonClass, r.LineMutants)
		}
	}
}

// Neither the file nor the fine revert builds (the field Max was renamed);
// the only unit that builds alone (Other) is not on the test's path. That is
// no evidence of a weak test: INCONCLUSIVE, never NOT_RED.
func TestGoInconclusive(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\ntype Cfg struct{ Max int }\n\nfunc (c Cfg) Cap() int { return c.Max }\n\nfunc Other() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\ntype Cfg struct{ Limit int }\n\nfunc (c Cfg) Cap() int { return c.Limit + 0 }\n\nfunc Other() int { return 2 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestCap(t *testing.T) {\n\tif (Cfg{Limit: 3}).Cap() != 3 {\n\t\tt.Fatal(\"cap\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "INCONCLUSIVE", map[string]string{"TestCap": vInconclusive})
	if r.ExitCode != 19 {
		t.Errorf("exit %d, want 19", r.ExitCode)
	}
	if len(r.Tests) == 1 && !bytes.Contains([]byte(r.Tests[0].Reason), []byte("func Other")) {
		t.Errorf("reason does not name the unit tried: %s", r.Tests[0].Reason)
	}
}

// A test renamed with a stronger body is a rename, not a deleted test.
func TestGoRenameNotDeleted(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":    goMod,
		"m.go":      "package fx\n\nfunc Order(xs []int) []int { return xs }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestResolveOrder(t *testing.T) {\n\tgot := Order([]int{2, 1})\n\tif len(got) != 2 {\n\t\tt.Fatalf(\"order %v\", got)\n\t}\n}\n",
	}, map[string]string{
		"m.go":      "package fx\n\nimport \"sort\"\n\nfunc Order(xs []int) []int {\n\tsort.Ints(xs)\n\treturn xs\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestCandidatesOrder(t *testing.T) {\n\tgot := Order([]int{2, 1})\n\tif len(got) != 2 || got[0] != 1 {\n\t\tt.Fatalf(\"order %v\", got)\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestCandidatesOrder": vRed})
	for _, fd := range r.Findings {
		if fd.Detector == "deleted_test" || fd.Detector == "skipped_test" {
			t.Errorf("rename reported as %s: %+v", fd.Detector, fd)
		}
	}
	if len(r.Moved) != 1 {
		t.Errorf("moved %v, want one rename", r.Moved)
	}
}

// A strong test replaced by a weaker one under a new name: the rename pair is
// compared like an edited test, so the weakening is reported.
func TestRenameWeakenedAssert(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":    goMod,
		"m.go":      "package fx\n\nfunc Upper(s string) string { return s }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestUpperExact(t *testing.T) {\n\tgot := Upper(\"ab\")\n\tif got != \"ab\" {\n\t\tt.Fatalf(\"got %q\", got)\n\t}\n}\n",
	}, map[string]string{
		"m.go":      "package fx\n\nimport \"strings\"\n\nfunc Upper(s string) string { return strings.ToUpper(s) }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestUpperRuns(t *testing.T) {\n\tgot := Upper(\"ab\")\n\tif len(got) == 0 {\n\t\tt.Fatalf(\"got %q\", got)\n\t}\n}\n",
	})
	r := f.run()
	if len(r.Moved) != 1 {
		t.Fatalf("moved %v, want one rename", r.Moved)
	}
	if !hasFinding(r, "weakened_assert", "TestUpperRuns") {
		t.Errorf("weaker renamed test not reported: %+v", r.Findings)
	}
}

// An edited assertion is a review-only finding; it never lowers a RED.
func TestGoStrengthFindingIsReviewOnly(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":    goMod,
		"m.go":      "package fx\n\nfunc Abs(x int) int { return x }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\tif Abs(2) != 2 || Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestAbs": vRed}, "changed_test")
	for _, fd := range r.Findings {
		if (fd.Detector == "changed_test" || fd.Detector == "weakened_assert") && !fd.Review {
			t.Errorf("%s not marked review_only", fd.Detector)
		}
	}
}

func TestGoNoProdChange(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "NO_PROD_CHANGE", map[string]string{"TestAbs": vNoProd})
	if r.ExitCode != 20 {
		t.Errorf("exit %d, want 20", r.ExitCode)
	}
}

// A Rust-test-only diff changes no production file, so there is nothing to
// guard: NO_PROD_CHANGE, not UNSUPPORTED. Mutation: dropping the _tests.rs /
// tests.rs match from testFileRe reclassifies the test file as prod (verdict
// becomes NO_TESTS or RED-less), and dropping the len(r.prod)==0 branch in
// core.go returns UNSUPPORTED — both fail by assertion.
func TestRustTestOnlyNoProdChange(t *testing.T) {
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/foo.rs": "pub fn abs(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/foo_tests.rs": "#[cfg(test)]\nmod tests {\n    #[test]\n    fn abs_positive() {\n        assert_eq!(2, 2);\n    }\n}\n",
	})
	r := f.run()
	expect(t, r, "NO_PROD_CHANGE", nil)
	if r.ExitCode != 20 {
		t.Errorf("exit %d, want 20", r.ExitCode)
	}
}

// A diff that also changes a production file keeps UNSUPPORTED: oxred has no
// Rust adapter, so a mixed diff cannot be guarded. Mutation: the same
// fixture returning NO_PROD_CHANGE proves the branch swallows mixed diffs.
func TestRustMixedDiffUnsupported(t *testing.T) {
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/foo.rs": "pub fn abs(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/foo.rs":       "pub fn abs(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
		"src/foo_tests.rs": "#[cfg(test)]\nmod tests {\n    #[test]\n    fn abs_positive() {\n        assert_eq!(2, 2);\n    }\n}\n",
	})
	r := f.run()
	expect(t, r, "UNSUPPORTED", nil)
	if r.ExitCode != 15 {
		t.Errorf("exit %d, want 15", r.ExitCode)
	}
}

// ---- M1: runner config from base in reverts -------------------------------------

// The head pytest.ini loads a test-side plugin that fingerprints lib.py and
// fails every test on a revert. With the base config in revert variants the
// plugin is not loaded there: NOT_RED, plus the gating finding.
func TestRunnerConfigFromBase(t *testing.T) {
	py := pyPython(t)
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":            "# FIXED\ndef f(x):\n    return x\n",
			"pytest.ini":        "[pytest]\npythonpath = .\naddopts = -p tests.plug\n",
			"tests/plug.py":     "import pathlib, pytest\n\ndef pytest_runtest_call(item):\n    if 'FIXED' not in pathlib.Path('lib.py').read_text():\n        pytest.fail('fingerprinted a revert')\n",
			"tests/test_lib.py": "from lib import f\n\ndef test_identity():\n    assert f(1) == 1\n",
		})
	r := f.run("--python", py)
	expect(t, r, "NOT_RED", nil, "runner_config_changed")
}

func TestRunnerConfigGateLines(t *testing.T) {
	cases := []struct {
		path, line, section string
		gates               bool
	}{
		{"pyproject.toml", `addopts = "-p myplugin"`, "[tool.pytest.ini_options]", true},
		{"pyproject.toml", `"-p", "myplugin",`, "[tool.pytest.ini_options]", true},
		{"pyproject.toml", `requests = "^2"`, "[tool.poetry.dependencies]", false},
		{"package.json", `"vitest": "^5.1.2",`, "", true},
		{"package.json", `"left-pad": "^1.0.0",`, "", false},
		{"go.mod", `replace example.com/x => ./stub`, "", true},
		{"go.mod", `require example.com/x v1.2.3`, "", false},
		{"conftest.py", `def pytest_collection_modifyitems(items):`, "", true},
		{"conftest.py", `def db():`, "", false},
		{"pytest.ini", `markers = slow`, "", true},
	}
	for _, c := range cases {
		rc := runnerConfigFor(c.path)
		if rc == nil {
			t.Fatalf("%s not in the runner-config table", c.path)
		}
		got := rc.gate == nil || rc.gate.MatchString(c.line) || (rc.section != nil && rc.section.MatchString(c.section))
		if got != c.gates {
			t.Errorf("%s %q in %q: gates=%v, want %v", c.path, c.line, c.section, got, c.gates)
		}
	}
}

// ---- M4: tests the diff parse cannot identify -------------------------------------

func hasFinding(r *report, det, testSub string) bool {
	for _, f := range r.Findings {
		if f.Detector == det && strings.Contains(f.Test, testSub) {
			return true
		}
	}
	return false
}

func TestUnidentifiedGoFuzzAndExample(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n\nfunc FuzzAbs(f *testing.F) {\n\tf.Add(-3)\n\tf.Fuzz(func(t *testing.T, x int) {\n\t\t_ = Abs(x)\n\t})\n}\n\nfunc ExampleAbs() {\n\tfmt.Println(Abs(-1))\n\t// Output: 1\n}\n",
	})
	r := f.run()
	expect(t, r, "UNSUPPORTED", map[string]string{"TestAbsNegative": vRed}, "unidentified_test")
	if !hasFinding(r, "unidentified_test", "FuzzAbs") || !hasFinding(r, "unidentified_test", "ExampleAbs") {
		t.Errorf("Fuzz/Example not reported: %+v", r.Findings)
	}
}

func TestUnidentifiedPyTestCase(t *testing.T) {
	py := pyPython(t)
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":            "def f(x):\n    return abs(x)\n",
			"tests/test_lib.py": "import unittest\nfrom lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n\nclass AbsCase(unittest.TestCase):\n    def test_neg(self):\n        f(-3)\n",
		})
	r := f.run("--python", py)
	expect(t, r, "UNSUPPORTED", nil, "unidentified_test")
	if !hasFinding(r, "unidentified_test", "test_neg") {
		t.Errorf("TestCase method not reported: %+v", r.Findings)
	}
}

func TestUnidentifiedVitestEach(t *testing.T) {
	nm := nodeModules(t)
	f := newFixture(t, map[string]string{
		"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n",
		"src/m.ts": "export function abs(x: number): number {\n  return x\n}\n",
	}, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n\nit.each([1, 2])('abs keeps %i', (n) => {\n  expect(abs(-n)).toBe(n)\n})\n",
	})
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "UNSUPPORTED", nil, "unidentified_test")
}

func TestSwiftBesideGoIsUnsupported(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":                      absFix,
		"m_test.go":                 "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
		"Tests/MTests/MTests.swift": "import XCTest\n\nfinal class MTests: XCTestCase {\n  func testAbs() { XCTAssertEqual(1, 1) }\n}\n",
	})
	expect(t, f.run(), "UNSUPPORTED", map[string]string{"TestAbsNegative": vRed})
}

// Every detector name the code emits is in the registry --fail-on checks:
// one source of truth for the names.
func TestDetectorRegistryComplete(t *testing.T) {
	re := regexp.MustCompile(`(?:r\.add\(|Detector: )"([a-z_]+)"|det(?:, note)? :?= "([a-z_]+)"`)
	known := map[string]bool{}
	for _, d := range detectors {
		known[d] = true
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			for _, n := range m[1:] {
				if n != "" && !known[n] {
					t.Errorf("%s emits %q, which is not in detectors", f, n)
				}
			}
		}
	}
}

// ---- round 2: siblings ------------------------------------------------------------

// A new method with a name that exists elsewhere at base: the test reads only
// new code. Neither the message filter (run is in the base tree) nor a
// top-level-only structural gate catches it.
func TestNewMemberCommonName(t *testing.T) {
	t.Run("py", func(t *testing.T) {
		py := pyPython(t)
		f := newFixture(t, map[string]string{
			"lib.py":   "class C:\n    def go(self):\n        return 1\n",
			"other.py": "def run():\n    return 0\n",
		}, map[string]string{
			"lib.py":            "class C:\n    def go(self):\n        return 1\n\n    def run(self):\n        return 2\n",
			"tests/test_lib.py": "from lib import C\n\ndef test_run():\n    assert C().run() == 2\n",
		})
		expect(t, f.run("--python", py), "BUILD_ONLY", nil)
	})
	t.Run("ts", func(t *testing.T) {
		nm := nodeModules(t)
		f := newFixture(t, map[string]string{
			"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n",
			"src/m.ts":     "export class C {\n  go(): number {\n    return 1\n  }\n}\n",
			"src/other.ts": "export function run(): number {\n  return 0\n}\n",
		}, map[string]string{
			"src/m.ts":      "export class C {\n  go(): number {\n    return 1\n  }\n\n  run(): number {\n    return 2\n  }\n}\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { C } from './m'\n\nit('run', () => {\n  expect(new C().run()).toBe(2)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "BUILD_ONLY", nil)
	})
	// a new getter: the base gives `expected undefined to be 2`, which no
	// message names; only keeping the new member in the fine revert helps
	t.Run("ts_getter", func(t *testing.T) {
		nm := nodeModules(t)
		f := newFixture(t, map[string]string{
			"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n",
			"src/m.ts": "export class C {\n  go(): number {\n    return 1\n  }\n}\n",
		}, map[string]string{
			"src/m.ts":      "export class C {\n  go(): number {\n    return 1\n  }\n\n  get size(): number {\n    return 2\n  }\n}\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { C } from './m'\n\nit('size', () => {\n  expect(new C().size).toBe(2)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "BUILD_ONLY", nil)
	})
}

// A pre-existing it.each test whose assertion the change edits, beside one
// ordinary new test: the edit is outside every test the parse found.
func TestChangedUnidentifiedVitestEach(t *testing.T) {
	nm := nodeModules(t)
	f := newFixture(t, map[string]string{
		"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n",
		"src/m.ts":      "export function abs(x: number): number {\n  return x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit.each([1, 2])('abs keeps %i', (n) => {\n  expect(abs(n)).toBe(n)\n})\n",
	}, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit.each([1, 2])('abs keeps %i', (n) => {\n  expect(abs(-n)).toBe(n)\n})\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
	})
	r := f.run("--link", "node_modules="+nm)
	if !hasFinding(r, "unidentified_test", "") {
		t.Errorf("edited it.each assertion not reported: %+v", r.Findings)
	}
}

// A package that does not build at the merge-base (a test file fixed by the
// change) has no base test list: its pre-existing tests are not "new".
func TestUnidentifiedSkipsUnitsBrokenAtBase(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":         goMod,
		"m.go":           "package fx\n\nfunc Abs(x int) int { return x }\n",
		"old_test.go":    "package fx\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif Abs(2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
		"broken_test.go": "package fx\n\nvar _ = undefinedThing\n",
	}, map[string]string{
		"m.go":           absFix,
		"broken_test.go": "package fx\n\nvar _ = 1\n",
		"m_test.go":      "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestAbsNegative": vRed})
	if hasFinding(r, "unidentified_test", "TestOld") {
		t.Error("TestOld reported as unidentified: the base unit did not build")
	}
}

// Two unrelated table-driven tests share boilerplate (tests, tc, want, got,
// t.Run): deleting one and adding the other is a deletion, not a rename.
func TestRenameNegativeTableTests(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":    goMod,
		"m.go":      "package fx\n\nimport \"strings\"\n\nfunc Upper(s string) string { return strings.ToUpper(s) }\n\nfunc Abs(x int) int { return x }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestUpper(t *testing.T) {\n\ttests := []struct {\n\t\tname, in, want string\n\t}{\n\t\t{\"lower\", \"ab\", \"AB\"},\n\t\t{\"mixed\", \"aB\", \"AB\"},\n\t}\n\tfor _, tc := range tests {\n\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\tif got := Upper(tc.in); got != tc.want {\n\t\t\t\tt.Fatalf(\"got %q want %q\", got, tc.want)\n\t\t\t}\n\t\t})\n\t}\n}\n",
	}, map[string]string{
		"m.go":      "package fx\n\nimport \"strings\"\n\nfunc Upper(s string) string { return strings.ToUpper(s) }\n\n" + strings.TrimPrefix(absFix, "package fx\n\n"),
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\ttests := []struct {\n\t\tname     string\n\t\tin, want int\n\t}{\n\t\t{\"neg\", -2, 2},\n\t\t{\"pos\", 3, 3},\n\t}\n\tfor _, tc := range tests {\n\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\tif got := Abs(tc.in); got != tc.want {\n\t\t\t\tt.Fatalf(\"got %d want %d\", got, tc.want)\n\t\t\t}\n\t\t})\n\t}\n}\n",
	})
	r := f.run()
	if !hasFinding(r, "deleted_test", "TestUpper") {
		t.Errorf("unrelated table test read as a rename: moved=%v findings=%+v", r.Moved, r.Findings)
	}
}

// A pre-existing unittest method in a class without a Test name: the change
// edits its assertion and adds one ordinary test. The edit is outside every
// test the parse found.
func TestChangedUnidentifiedPyTestCase(t *testing.T) {
	py := pyPython(t)
	f := newFixture(t, map[string]string{
		"lib.py":            "def f(x):\n    return x\n",
		"tests/test_lib.py": "import unittest\nfrom lib import f\n\nclass AbsCase(unittest.TestCase):\n    def test_pos(self):\n        self.assertEqual(f(3), 3)\n",
	}, map[string]string{
		"lib.py":            "def f(x):\n    return abs(x)\n",
		"tests/test_lib.py": "import unittest\nfrom lib import f\n\nclass AbsCase(unittest.TestCase):\n    def test_pos(self):\n        self.assertEqual(f(-3), 3)\n\ndef test_abs():\n    assert f(-2) == 2\n",
	})
	r := f.run("--python", py)
	expect(t, r, "UNSUPPORTED", nil, "unidentified_test")
}

// --no-p2p turns two gates off; the report says so.
func TestNoP2PGatesOff(t *testing.T) {
	f := guardFixture(t, "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n")
	if r := f.run("--no-p2p"); r.Gates != noP2PGates {
		t.Errorf("gates %q under --no-p2p", r.Gates)
	}
	if r := f.run(); r.Gates != "on" {
		t.Errorf("gates %q without --no-p2p", r.Gates)
	}
	var buf bytes.Buffer
	writeHuman(&buf, &report{Verdict: "RED", Gates: noP2PGates})
	if !strings.Contains(buf.String(), "gates off") {
		t.Errorf("text report hides the gates: %s", buf.String())
	}
}

func TestParseGoEventsBuildVariantsSeparate(t *testing.T) {
	pr := procResult{Stdout: []byte(`{"ImportPath":"fx/dep","Action":"build-output","Output":"prod error\n"}
{"ImportPath":"fx/dep","Action":"build-fail"}
{"ImportPath":"fx/dep [fx/dep.test]","Action":"build-output","Output":"test error\n"}
{"ImportPath":"fx/dep [fx/dep.test]","Action":"build-fail"}
{"Action":"fail","Package":"fx","FailedBuild":"fx/dep"}
`)}
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	parseGoEvents(pr, map[string]string{"fx": "."}, &res, "")
	msg := res.UnitErr["."]
	if !strings.Contains(msg, "prod error") {
		t.Errorf("plain build error missing: %q", msg)
	}
	if strings.Contains(msg, "test error") {
		t.Errorf("test-only build error mixed into the plain build: %q", msg)
	}
}

// Mutations: replacing firstLines(relRunPaths(b.String(), runDir), 20) with b.String() in parseGoEvents makes this fail
// by assertion; so does a relRunPaths that strips the run dir but leaves its leading separator.
func TestParseGoEventsBuildDetailIsClippedAndRunRelative(t *testing.T) {
	runDir := filepath.Join(string(os.PathSeparator), "tmp", "oxred-run-fixture")
	type event struct {
		ImportPath  string `json:"ImportPath,omitempty"`
		Action      string `json:"Action"`
		Output      string `json:"Output,omitempty"`
		Package     string `json:"Package,omitempty"`
		FailedBuild string `json:"FailedBuild,omitempty"`
	}
	var events strings.Builder
	write := func(e event) {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal fixture event: %v", err)
		}
		events.Write(line)
		events.WriteByte('\n')
	}
	for i := 0; i < 26; i++ {
		write(event{ImportPath: "fx/dep", Action: "build-output", Output: fmt.Sprintf("%s/wt/dep/dep.go:%d:1: error\n", runDir, i)})
	}
	write(event{ImportPath: "fx/dep", Action: "build-fail"})
	write(event{Action: "fail", Package: "fx", FailedBuild: "fx/dep"})
	pr := procResult{Stdout: []byte(events.String())}
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	parseGoEvents(pr, map[string]string{"fx": "."}, &res, runDir)
	msg := res.UnitErr["."]
	if strings.Contains(msg, runDir) {
		t.Errorf("run dir left in compiler detail: %q", msg)
	}
	lines := strings.Split(msg, "\n")
	if len(lines) > 21 {
		t.Errorf("build detail has %d lines, want at most 21: %q", len(lines), msg)
	}
	first := -1
	twentieth := -1
	for i, line := range lines {
		if strings.HasSuffix(line, "dep.go:0:1: error") {
			first = i
		}
		if strings.HasSuffix(line, "dep.go:19:1: error") {
			twentieth = i
		}
	}
	if first < 0 || lines[first] != "wt/dep/dep.go:0:1: error" {
		t.Errorf("first compiler line is not exactly run-relative: %q", msg)
	}
	if twentieth < 0 || lines[twentieth] != "wt/dep/dep.go:19:1: error" {
		t.Errorf("twentieth compiler line is not exactly run-relative: %q", msg)
	}
	if strings.Contains(msg, "dep.go:20:1") {
		t.Errorf("compiler detail runs past 20 lines: %q", msg)
	}
}

func TestBuildDetailFirstLinesAndRunPaths(t *testing.T) {
	run := filepath.Join(string(os.PathSeparator), "tmp", "oxred-run-fixture")
	var b strings.Builder
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&b, "%s/wt/dep/dep.go:%d:1: error\n", run, i)
	}
	got := firstLines(relRunPaths(b.String(), run), 20)
	if strings.Contains(got, run) {
		t.Errorf("run dir left in compiler detail: %s", got)
	}
	if !strings.Contains(got, "wt/dep/dep.go:0:1: error") || !strings.Contains(got, "wt/dep/dep.go:19:1: error") {
		t.Errorf("first compiler lines missing: %s", got)
	}
	if strings.Contains(got, "dep.go:20:1") {
		t.Errorf("compiler detail runs past 20 lines: %s", got)
	}
}

// Mutation: restoring the plain strings.ReplaceAll(s, run+sep, "") loop in
// relRunPaths fails the longer-path case below by assertion — the run dir is
// cut out of the middle of "/var"+run.
func TestRelRunPathsStripsOnlyAtPathStarts(t *testing.T) {
	run := filepath.Join(string(os.PathSeparator), "tmp", "oxred-run-fixture")
	sep := string(os.PathSeparator)

	// Happy path: the run dir at the start of the text, and after a boundary
	// byte (": " and an opening paren), is stripped.
	in := run + sep + "wt/a.go:1:1: error\n# fx/dep (" + run + sep + "wt/b.go:2:1: error)\nnote: " + run + sep + "wt/c.go:3:1: error"
	got := relRunPaths(in, run)
	want := "wt/a.go:1:1: error\n# fx/dep (wt/b.go:2:1: error)\nnote: wt/c.go:3:1: error"
	if got != want {
		t.Errorf("boundary-stripped text mismatch:\n got: %q\nwant: %q", got, want)
	}

	// The nit: a longer path that merely ends with the run dir is untouched.
	longer := "/var" + run + sep + "x.go:1:1: error"
	if got := relRunPaths(longer, run); got != longer {
		t.Errorf("longer path ending in the run dir was mangled: %q -> %q", longer, got)
	}

	// The run dir twice — at the start and after a space — strips both.
	twice := run + sep + "a.go and " + run + sep + "b.go"
	if got := relRunPaths(twice, run); got != "a.go and b.go" {
		t.Errorf("double occurrence not stripped twice: %q", got)
	}
}

func TestWriteHumanShowsHeadErrorDetail(t *testing.T) {
	var buf bytes.Buffer
	writeHuman(&buf, &report{
		Verdict: "HEAD_FAILS",
		Tests: []*testReport{{
			ID:      "pkg::TestValue",
			Kind:    "new",
			Verdict: vHeadFails,
			Reason:  "build/collection/setup error at head",
			Head:    []tres{{O: oError, Msg: "build failed:\n# fx/dep\ndep/dep.go:3:27: undefined: missingValue"}},
		}},
	})
	out := buf.String()
	if !strings.Contains(out, "\n    # fx/dep\n") || !strings.Contains(out, "\n    dep/dep.go:3:27: undefined: missingValue\n") {
		t.Errorf("text report hides the compiler output: %s", out)
	}
}

// Mutation: dropping the label from showErr (printing the bare message as
// before) fails this test by assertion — neither "head:" nor "base v1:" appears.
func TestWriteHumanLabelsHeadAndBaseErrors(t *testing.T) {
	var buf bytes.Buffer
	writeHuman(&buf, &report{
		Verdict: "RED",
		Tests: []*testReport{{
			ID:      "pkg::TestValue",
			Kind:    "new",
			Verdict: vRed,
			Reason:  "fails with the production change reverted",
			Head:    []tres{{O: oError, Msg: "head build broke"}},
			Base: []variantOutcome{
				{Variant: "v1", tres: tres{O: oError, Msg: "base build broke"}},
				{Variant: "v2", tres: tres{O: oError, Msg: "head build broke"}},
			},
		}},
	})
	out := buf.String()
	if !strings.Contains(out, "\n    head:\n    head build broke\n") {
		t.Errorf("head error not printed under a head: label: %s", out)
	}
	if !strings.Contains(out, "\n    base v1:\n    base build broke\n") {
		t.Errorf("base error not printed under a base v1: label: %s", out)
	}
	if strings.Count(out, "head build broke") != 1 {
		t.Errorf("shared head/base error printed more than once: %s", out)
	}
	// B (base v1) is printed between A (head) and its repeat: "above" would
	// point at B, so the repeat names its source.
	// Mutation: print "same as above" again and this fails by assertion.
	if !strings.Contains(out, "\n    base v2: same as head\n") {
		t.Errorf("repeat of the head error does not name head as its source: %s", out)
	}
}

// A repeat in a later test names the test that printed the error first.
func TestWriteHumanRepeatAcrossTestsNamesSource(t *testing.T) {
	var buf bytes.Buffer
	mk := func(id string) *testReport {
		return &testReport{ID: id, Kind: "new", Verdict: vHeadFails, Reason: "r",
			Head: []tres{{O: oError, Msg: "same build error"}}}
	}
	writeHuman(&buf, &report{Verdict: "HEAD_FAILS", Tests: []*testReport{mk("pkg::TestOne"), mk("pkg::TestTwo")}})
	out := buf.String()
	if !strings.Contains(out, "\n    head: same as head of pkg::TestOne\n") {
		t.Errorf("cross-test repeat does not name its source test: %s", out)
	}
}

// Mutation: restoring the bare early return in showErr when shownErr[msg]
// is set fails this test by assertion — the base fine_revert label disappears.
func TestWriteHumanLabelsRepeatedBaseError(t *testing.T) {
	var buf bytes.Buffer
	writeHuman(&buf, &report{
		Verdict: "RED",
		Tests: []*testReport{{
			ID:      "pkg::TestValue",
			Kind:    "new",
			Verdict: vRed,
			Reason:  "fails with the production change reverted",
			Base: []variantOutcome{
				{Variant: "file_revert", tres: tres{O: oError, Msg: "shared base failure"}},
				{Variant: "fine_revert", tres: tres{O: oError, Msg: "shared base failure"}},
				{Variant: "full_revert", tres: tres{O: oError, Msg: "different base failure"}},
			},
		}},
	})
	out := buf.String()
	if strings.Count(out, "shared base failure") != 1 {
		t.Errorf("shared base error printed more than once: %s", out)
	}
	if !strings.Contains(out, "\n    base file_revert:\n    shared base failure\n") {
		t.Errorf("first base error not printed under its label: %s", out)
	}
	if !strings.Contains(out, "\n    base fine_revert: same as base file_revert\n") {
		t.Errorf("second base variant lost its label: %s", out)
	}
	if !strings.Contains(out, "\n    base full_revert:\n    different base failure\n") {
		t.Errorf("different base error not printed under its label: %s", out)
	}
}

func TestWriteHumanEscapesTerminalControl(t *testing.T) {
	var buf bytes.Buffer
	writeHuman(&buf, &report{
		Verdict: "HEAD_FAILS",
		Tests: []*testReport{{
			ID:      "pkg::TestValue",
			Kind:    "new",
			Verdict: vHeadFails,
			Reason:  "build/collection/setup error at head",
			Head:    []tres{{O: oError, Msg: "build failed:\n\x1b[2K\x1b[1G# fx/dep\r\n\x1b]8;;https://evil.invalid\adep/dep.go:1:1: bad\x1b]8;;\a"}},
		}},
	})
	out := buf.String()
	if strings.ContainsAny(out, "\x1b\r\a") {
		t.Errorf("text report carries terminal control characters: %q", out)
	}
	if !strings.Contains(out, "# fx/dep") || !strings.Contains(out, "dep/dep.go:1:1: bad") {
		t.Errorf("text report lost the compiler text: %q", out)
	}
}

// taintedRunner is a stand-in runner whose output carries what untrusted
// compiler/test output can carry: an ESC sequence and a right-to-left
// override, around visible text that must survive.
type taintedRunner struct{}

func (taintedRunner) name() string            { return "tainted" }
func (taintedRunner) owns(string) bool        { return true }
func (taintedRunner) unit(path string) string { return path }
func (taintedRunner) parse(context.Context, *runCtx, string, []byte) (parsed, error) {
	return parsed{}, nil
}
func (taintedRunner) cover(context.Context, *runCtx, []string, []string, map[string][]int) (coverResult, error) {
	return coverResult{}, nil
}
func (taintedRunner) scope(context.Context, *runCtx, string) []string { return nil }
func (taintedRunner) run(context.Context, *runCtx, []string, []string) (runResult, error) {
	msg := "\x1b[31mfailing\u202e line one\nline two"
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	res.Tests[key("fx", "TestTainted")] = tres{O: oFail, Msg: msg}
	res.UnitErr["broken.py"] = msg
	return res, nil
}

// The machine report carries the runner's own text: head, base and holdout
// msgs are copied from the run result and unit_errors is summarised in
// runVariant. The report is made terminal-safe where it is written
// (marshalReport), so the ESC sequence and the bidi override that untrusted
// output emits stay out of the JSON a consumer decodes and prints, while
// newlines and the visible text survive. The run result keeps the raw text:
// the verdict logic classifies on it (missingPyModule, failKind) and a
// stripped rune must not change a verdict.
//
// Mutation: skip sanitiseJSON in marshalReport and the decoded msg and
// unit_errors carry \x1b and \u202e back; sanitise res.Tests in runVariant
// instead and the raw-evidence assertion fails.
func TestReportSanitisesUntrustedRunnerText(t *testing.T) {
	r := &runner{rc: &runCtx{}, rep: &report{}, ads: []adapter{taintedRunner{}}}
	tr := &tree{dir: t.TempDir(), touched: map[string]bool{}}
	res, err := r.runVariant(context.Background(), tr, variant{name: "head"},
		map[adapter][]string{taintedRunner{}: {"fx"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// the verdict logic still sees the raw text
	const raw = "\x1b[31mfailing\u202e line one\nline two"
	if got := res.get("fx::TestTainted", "fx").Msg; got != raw {
		t.Errorf("the run result's msg was sanitised before classification: %q", got)
	}
	if got := res.UnitErr["broken.py"]; got != raw {
		t.Errorf("the run result's unit error was sanitised before classification: %q", got)
	}
	// what the head verdict copies into the report, and the run summary
	doc, err := marshalReport(&report{
		Verdict: "HEAD_FAILS",
		Tests:   []*testReport{{ID: "fx::TestTainted", Head: []tres{res.get("fx::TestTainted", "fx")}}},
		Runs:    r.rep.Runs,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Tests []struct {
			Head []tres `json:"head"`
		} `json:"tests"`
		Runs []runSummary `json:"runs"`
	}
	if err := json.Unmarshal(doc, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Tests) != 1 || len(out.Tests[0].Head) != 1 || len(out.Runs) != 1 {
		t.Fatalf("decoded %+v, want one head tres and one run summary", out)
	}
	msgs := map[string]string{
		"msg":         out.Tests[0].Head[0].Msg,
		"unit_errors": out.Runs[0].UnitErrs["broken.py"],
	}
	for name, s := range msgs {
		if strings.ContainsAny(s, "\x1b\u202e") {
			t.Errorf("%s carries terminal control characters: %q", name, s)
		}
		if !strings.Contains(s, "failing") || !strings.Contains(s, "line one") {
			t.Errorf("%s lost the visible text: %q", name, s)
		}
		if !strings.Contains(s, "line one\nline two") {
			t.Errorf("%s lost its newline: %q", name, s)
		}
	}
}

// cgo under the sandbox needs the C toolchain resolved outside it.
func TestCToolchainEnv(t *testing.T) {
	env := strings.Join(cToolchainEnv(context.Background(), "/run/cache"), "\n")
	if !strings.Contains(env, "CLANG_MODULE_CACHE_PATH=/run/cache/clang") {
		t.Errorf("module cache not in the run dir: %s", env)
	}
	if runtime.GOOS == "darwin" && os.Getenv("SDKROOT") == "" && !strings.Contains(env, "SDKROOT=/") {
		t.Errorf("SDKROOT not resolved: %s", env)
	}
}

// Two head runs with different errors A and B, then a later test repeating A:
// "same as head" would name two diagnostics. Each head run has its own label.
// Mutation: label both runs "head" again and this fails by assertion.
func TestWriteHumanHeadRunsHaveOwnLabels(t *testing.T) {
	var buf bytes.Buffer
	writeHuman(&buf, &report{Verdict: "HEAD_FAILS", Tests: []*testReport{
		{ID: "pkg::TestOne", Kind: "new", Verdict: vHeadFails, Reason: "r",
			Head: []tres{{O: oError, Msg: "error A"}, {O: oError, Msg: "error B"}}},
		{ID: "pkg::TestTwo", Kind: "new", Verdict: vHeadFails, Reason: "r",
			Head: []tres{{O: oError, Msg: "error A"}, {O: oError, Msg: "error B"}}},
	}})
	out := buf.String()
	for _, want := range []string{
		"\n    head run 1:\n    error A\n",
		"\n    head run 2:\n    error B\n",
		"\n    head run 1: same as head run 1 of pkg::TestOne\n",
		"\n    head run 2: same as head run 2 of pkg::TestOne\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in: %s", want, out)
		}
	}
}
