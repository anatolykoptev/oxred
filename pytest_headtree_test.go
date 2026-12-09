// SPDX-License-Identifier: Apache-2.0

package main

// A pytest run that dies at head on "No module named '<top>'" stays
// HEAD_FAILS (exit 13) when <top> is a project module — it exists in the
// head tree — and is INCONCLUSIVE (exit 19) otherwise. Modeled on
// TestPytestMissingImportInconclusive in verdicts_test.go: a stub
// interpreter makes collection die on the import, so no test runs.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func missingImportStub(t *testing.T, mod string) string {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "fakepython")
	script := "#!/bin/sh\n" +
		"echo \"ImportError while loading conftest 'conftest.py'.\" >&2\n" +
		"echo \"ModuleNotFoundError: No module named '" + mod + "'\" >&2\n" +
		"exit 4\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub
}

func TestPytestMissingProjectModuleHeadFails(t *testing.T) {
	stub := missingImportStub(t, "psycopg")
	// psycopg is a package in the head tree: a project module, so the
	// missing import is a collection failure of the code under test.
	f := newFixture(t,
		map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":              "def f(x):\n    return abs(x)\n",
			"psycopg/__init__.py": "conn = None\n",
			"tests/test_lib.py":   "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
		})
	r := f.run("--python", stub)
	// Mutation: replace the headHasPyModule(t.index, top) call in
	// execute.go with false; the verdict becomes INCONCLUSIVE and this
	// assertion fails.
	expect(t, r, "HEAD_FAILS", map[string]string{"test_abs": vHeadFails})
	if r.ExitCode != 13 {
		t.Errorf("exit %d, want 13", r.ExitCode)
	}
	if len(r.Tests) != 1 {
		t.Fatalf("want one test report, got %d", len(r.Tests))
	}
	if want := "build/collection/setup error at head"; r.Tests[0].Reason != want {
		t.Errorf("reason %q, want %q", r.Tests[0].Reason, want)
	}
}

func TestPytestMissingProjectSubmoduleHeadFails(t *testing.T) {
	stub := missingImportStub(t, "pkg.new")
	// pkg is a package in the head tree: the missing pkg.new submodule is a
	// collection failure of the code under test.
	f := newFixture(t,
		map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":            "def f(x):\n    return abs(x)\n",
			"pkg/__init__.py":   "value = 1\n",
			"tests/test_lib.py": "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
		})
	r := f.run("--python", stub)
	// Mutation: replacing `top, _, _ := strings.Cut(mod, ".")` with
	// `top := mod` in execute.go makes the verdict INCONCLUSIVE and this
	// test fails by assertion.
	expect(t, r, "HEAD_FAILS", map[string]string{"test_abs": vHeadFails})
	if r.ExitCode != 13 {
		t.Errorf("exit %d, want 13", r.ExitCode)
	}
	if len(r.Tests) != 1 {
		t.Fatalf("want one test report, got %d", len(r.Tests))
	}
	if want := "build/collection/setup error at head"; r.Tests[0].Reason != want {
		t.Errorf("reason %q, want %q", r.Tests[0].Reason, want)
	}
}

func TestPytestMissingProjectModuleAbsentInconclusive(t *testing.T) {
	stub := missingImportStub(t, "psycopg")
	// The head tree has psycopg_extras but not psycopg: whole-name
	// comparison, so the missing module is not a project module.
	f := newFixture(t,
		map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py":                     "def f(x):\n    return abs(x)\n",
			"psycopg_extras/__init__.py": "conn = None\n",
			"tests/test_lib.py":          "from lib import f\n\ndef test_abs():\n    assert f(-2) == 2\n",
		})
	r := f.run("--python", stub)
	// Mutation: replace the headHasPyModule(t.index, top) call in
	// execute.go with true; the verdict becomes HEAD_FAILS and this
	// assertion fails.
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
}
