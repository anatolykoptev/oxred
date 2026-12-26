// SPDX-License-Identifier: Apache-2.0

package main

// Self-tests: every verdict on throwaway fixture repos. Run through
// ./selftest.sh, which provides a pinned pytest venv (OXRED_PYTHON) and a
// node_modules with vitest + typescript (OXRED_NODE_MODULES). A missing runner
// fails the suite; nothing is skipped.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == goCacheProgCmd { // the test binary stands in for oxred
		os.Exit(goCacheProg(os.Args[2:], os.Stdin, os.Stdout))
	}
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR"} {
		os.Unsetenv(k)
	}
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	lock, _ := os.MkdirTemp("", "oxred-selftest-lock-")
	os.Setenv("OXRED_LOCK", filepath.Join(lock, "lock"))
	os.Setenv("OXRED_HISTORY", filepath.Join(lock, "history.jsonl")) // runs under test never write the real history
	os.Setenv("GIT_AUTHOR_NAME", "fx")
	os.Setenv("GIT_AUTHOR_EMAIL", "fx@example.invalid")
	os.Setenv("GIT_COMMITTER_NAME", "fx")
	os.Setenv("GIT_COMMITTER_EMAIL", "fx@example.invalid")
	if nm := os.Getenv("OXRED_NODE_MODULES"); nm != "" {
		// The self-test cache already holds the pinned TypeScript 6: use it as
		// the fallback so no test installs one over the network.
		typescriptFallback = func(context.Context) string { return filepath.Dir(nm) }
	}
	// In an OxRed run the outer Go build writes a private overlay, not
	// the disk cache each nested fixture reads. Seed that run-local disk
	// cache once so each fixture need not rebuild the test harness.
	if strings.Contains(os.Getenv("GOCACHEPROG"), " "+goCacheProgCmd+" ") {
		cmd := exec.Command("go", "build", "testing", "testing/internal/testdeps")
		cmd.Env = cleanEnv("GOCACHEPROG=")
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

type fixture struct {
	t    *testing.T
	dir  string
	base string
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newFixture commits base files, then head changes (nil content = delete).
func newFixture(t *testing.T, base, head map[string]string) *fixture {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	write := func(files map[string]string) {
		for p, c := range files {
			full := filepath.Join(dir, p)
			if c == "\x00" {
				os.Remove(full)
				continue
			}
			os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gitT(t, dir, "add", "-A")
		gitT(t, dir, "commit", "-q", "-m", "c", "--allow-empty")
	}
	write(base)
	b := gitT(t, dir, "rev-parse", "HEAD")
	write(head)
	return &fixture{t: t, dir: dir, base: b}
}

func (f *fixture) run(extra ...string) *report {
	f.t.Helper()
	out := filepath.Join(f.t.TempDir(), "r.json")
	args := append([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--json", out, "--timeout", "3m"}, extra...)
	var stderr bytes.Buffer
	code := realMain(args, &bytes.Buffer{}, &stderr)
	b, err := os.ReadFile(out)
	if err != nil {
		f.t.Fatalf("no JSON (exit %d): %s", code, stderr.String())
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		f.t.Fatal(err)
	}
	if r.ExitCode != code {
		f.t.Fatalf("exit %d but JSON says %d", code, r.ExitCode)
	}
	f.t.Logf("%s", stderr.String())
	return &r
}

func expect(t *testing.T, r *report, verdict string, tests map[string]string, findings ...string) {
	t.Helper()
	if r.Verdict != verdict {
		t.Errorf("verdict %s, want %s (%s) %s", r.Verdict, verdict, r.Reason, r.Error)
	}
	for name, want := range tests {
		got := "<missing>"
		for _, tr := range r.Tests {
			if tr.Name == name {
				got = tr.Verdict
			}
		}
		if got != want {
			t.Errorf("test %s: %s, want %s", name, got, want)
		}
	}
	have := map[string]bool{}
	for _, f := range r.Findings {
		have[f.Detector] = true
	}
	for _, f := range findings {
		if !have[f] {
			t.Errorf("finding %s missing; got %+v", f, r.Findings)
		}
	}
}

const goMod = "module fx\n\ngo 1.22\n"

// ---- Go ----------------------------------------------------------------------

func TestGoRed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	expect(t, f.run(), "RED", map[string]string{"TestAbsNegative": vRed})
}

func TestGoBuildFailureDetail(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod":     goMod,
		"m.go":       "package fx\n\nimport \"fx/dep\"\n\nfunc Value() int { return dep.Value() }\n",
		"dep/dep.go": "package dep\n\nfunc Value() int { return 1 }\n",
	}, map[string]string{
		"dep/dep.go": "package dep\n\nfunc Value() int { return missingValue }\n",
		"m_test.go":  "package fx\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatal(\"value\")\n\t}\n}\n",
	})
	r := f.run("--no-p2p")
	expect(t, r, "HEAD_FAILS", map[string]string{"TestValue": vHeadFails})
	for _, tr := range r.Tests {
		for _, h := range tr.Head {
			if !strings.Contains(h.Msg, "# fx/dep") || !strings.Contains(h.Msg, "dep/dep.go:3:27: undefined: missingValue") {
				t.Errorf("head msg lacks the compiler output: %q", h.Msg)
			}
		}
	}
}

// Mutation: passing "" as runDir at the parseGoEvents call in goAdapter.run makes this fail by assertion.
func TestGoBuildFailureDetailStripsRunDir(t *testing.T) {
	// The fixture needs a working cgo toolchain; a gate without one must say so, not pass or fail on the wrong thing.
	if _, err := exec.LookPath("cc"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("cgo prerequisite missing in CI: no C compiler (cc) on PATH")
		}
		t.Skip("no C compiler (cc) on PATH")
	}
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\n/* */\nimport \"C\"\n\nfunc Value() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\n/*\n#cgo LDFLAGS: ${SRCDIR}/missing.o\n*/\nimport \"C\"\n\nfunc Value() int { return 2 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 2 {\n\t\tt.Fatal(\"value\")\n\t}\n}\n",
	})
	r := f.run("--no-p2p", "--keep")
	if r.RunDir == "" {
		t.Fatal("--keep reported no run dir")
	}
	t.Cleanup(func() { _ = removeRunDir(r.RunDir) })
	expect(t, r, "HEAD_FAILS", map[string]string{"TestValue": vHeadFails})
	// The linker's wording differs (GNU ld, ld.lld, clang), so match the run-relative path itself: present, and not
	// preceded by a separator (a stripped run dir that leaves "/wt/missing.o" behind is still a leak).
	const want = "wt/missing.o"
	found := false
	for _, tr := range r.Tests {
		for _, h := range tr.Head {
			if strings.Contains(h.Msg, r.RunDir) {
				t.Errorf("head msg contains the run dir: %q", h.Msg)
			}
			for _, line := range strings.Split(h.Msg, "\n") {
				if strings.Contains(line, want) && !strings.Contains(line, "/"+want) {
					found = true
				}
			}
		}
	}
	if !found {
		t.Errorf("head msg has no linker line naming the run-relative path %q", want)
	}
}

// The test calls only the new helper; the call site change is what matters.
// File revert breaks the build; the finer revert keeps the helper and puts
// the call site back, and the test still passes: NOT_RED.
func TestGoHelperOnlyNotRed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Handle(s string) string { return s }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nimport \"strings\"\n\nfunc clean(s string) string { return strings.TrimSpace(s) }\n\nfunc Handle(s string) string { return clean(s) }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestClean(t *testing.T) {\n\tif clean(\" a \") != \"a\" {\n\t\tt.Fatal(\"clean\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "NOT_RED", map[string]string{"TestClean": vNotRed})
	if r.Tests[0].Variant != "fine_revert" {
		t.Errorf("decided by %q, want fine_revert", r.Tests[0].Variant)
	}
}

// Compile-only file revert recovered by the finer revert: the test uses a
// new symbol and checks the changed behaviour.
func TestGoFinerRevertRed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Clamp(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Limit() int { return 10 }\n\nfunc Clamp(x int) int {\n\tif x > Limit() {\n\t\treturn Limit()\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestClampCaps(t *testing.T) {\n\tif Clamp(Limit()+5) != Limit() {\n\t\tt.Fatal(\"cap\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestClampCaps": vRed})
	if r.Tests[0].Variant != "fine_revert" {
		t.Errorf("decided by %q, want fine_revert", r.Tests[0].Variant)
	}
}

// The struct field Max is renamed to Limit (types stay at head), so every
// joint revert that restores Cap's base body breaks the build; the
// single-unit revert of Add alone builds and fails: RED by mutants.
func TestGoMutantKillsRed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\ntype Cfg struct{ Max int }\n\nfunc (c Cfg) Cap() int { return c.Max }\n\nfunc Add(x, y int) int { return x + y }\n",
	}, map[string]string{
		"m.go":      "package fx\n\ntype Cfg struct{ Limit int }\n\nfunc (c Cfg) Cap() int { return c.Limit }\n\nfunc Add(x, y int) int { return x + min(y, 10) }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAddCaps(t *testing.T) {\n\tif Add(1, 20) != (Cfg{Limit: 11}).Limit {\n\t\tt.Fatal(\"cap\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"TestAddCaps": vRed})
	if len(r.Tests) == 1 && r.Tests[0].Variant != "mutants" {
		t.Errorf("decided by %q, want mutants", r.Tests[0].Variant)
	}
}

// Pure addition: nothing to revert but the new function itself, so it is
// stubbed to zero results. A test that checks the value is RED; a test that
// only calls it (vacuous over the stub) is NOT_RED.
func TestGoStubPureAddition(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return 1 }\n\nfunc Double(x int) int { return 2 * x }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(3) != 6 {\n\t\tt.Fatal(\"double\")\n\t}\n}\n\nfunc TestDoubleRuns(t *testing.T) {\n\tif Double(3) < 0 {\n\t\tt.Fatal(\"negative\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "PARTIAL", map[string]string{"TestDouble": vRed, "TestDoubleRuns": vNotRed})
	for _, tr := range r.Tests {
		if tr.Variant != "mutants" {
			t.Errorf("%s decided by %q, want mutants (stub)", tr.Name, tr.Variant)
		}
	}
}

// Once every target has a confirmed kill the remaining mutants cannot change
// a verdict: the pass stops instead of spending the rest of the cap.
func TestMutantPassStopsWhenEveryTargetKilled(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return 1 }\n\nfunc A() int { return 1 }\n\nfunc B() int { return 1 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAOne(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal(\"a\")\n\t}\n}\n\nfunc TestATwo(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal(\"a\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "RED", map[string]string{"TestAOne": vRed, "TestATwo": vRed})
	if len(r.Mutants) != 1 {
		t.Fatalf("%d mutant runs, want 1: %+v", len(r.Mutants), r.Mutants)
	}
	for _, tr := range r.Tried {
		if tr.Variant == "mutants" && tr.Result != "1 single-unit reverts" {
			t.Fatalf("mutants tried = %q, want 1 single-unit reverts", tr.Result)
		}
	}
}

// Mixed diff: a changed function plus a new file. The fine rung reverts the
// changed function and keeps the new file, so a pure test of the new file's
// function passes it; that pass must go on to the stub rung, which kills
// TestDouble. TestDoubleRuns stays NOT_RED (vacuous over the stub).
// Mutation: drop the stub fallback after the fine step in execute and
// TestDouble comes out NOT_RED by assertion (fine_revert), not RED.
func TestGoMixedDiffNewFileStubbed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return 2 }\n",
		"n.go":      "package fx\n\nfunc Double(x int) int { return 2 * x }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif Old() != 2 {\n\t\tt.Fatal(\"old\")\n\t}\n}\n",
		"n_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(3) != 6 {\n\t\tt.Fatal(\"double\")\n\t}\n}\n\nfunc TestDoubleRuns(t *testing.T) {\n\tif Double(3) < 0 {\n\t\tt.Fatal(\"negative\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "PARTIAL", map[string]string{"TestOld": vRed, "TestDouble": vRed, "TestDoubleRuns": vNotRed})
}

// The stub rung must keep the fine revert's call sites reverted. Old() once
// returned 1; at head it delegates to Helper() of the new file, which also
// declares Want. The test compares Old() with Want, so the file revert does
// not build (Want is gone) and the fine revert (Old back to base, new file
// kept) passes. Stubbing Helper on the head tree would reinstate the call
// path and kill the test: a RED for a test that passes on the original body.
// Mutation: pass nil instead of fine.files to mutantPass in execute and this
// fails by assertion (RED instead of NOT_RED).
func TestGoMixedDiffStubKeepsRevertedCallSite(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return Helper() }\n",
		"n.go":      "package fx\n\nconst Want = 1\n\nfunc Helper() int { return 1 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestOldWant(t *testing.T) {\n\tif Old() != Want {\n\t\tt.Fatal(\"old\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "NOT_RED", map[string]string{"TestOldWant": vNotRed})
}

// A stub kill must hold on the head tree as well as on the fine-revert tree.
// TestDoubleGuarded reads m.go: at head (Old returns 2) it skips its check, on
// the fine-revert tree (Old back to base, returns 1) it checks Double, so the
// stub kills it on the fine-revert tree only. That is not a RED: the stub's
// effect depends on the reverted code.
// Mutation: drop the head-tree confirmation in execute and this fails by
// assertion (RED instead of INCONCLUSIVE; NOT_RED if only the override goes).
func TestGoMixedDiffStubKillOnFineTreeOnlyInconclusive(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Old() int { return 2 }\n",
		"n.go": "package fx\n\nfunc Double(x int) int { return 2 * x }\n",
		"n_test.go": "package fx\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n)\n\n" +
			"func TestDoubleGuarded(t *testing.T) {\n\tb, err := os.ReadFile(\"m.go\")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
			"\tif strings.Contains(string(b), \"return 2\") {\n\t\treturn\n\t}\n\tif Double(3) != 6 {\n\t\tt.Fatal(\"double\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "INCONCLUSIVE", map[string]string{"TestDoubleGuarded": vInconclusive})
}

// One stub kills on the fine-revert tree and a different stub on the head
// tree. TestTwoStubs checks A() on the fine-revert tree (m.go still returns 1)
// and B() at head (m.go returns 2); A and B live in the new file. No single
// stub kills it on both trees, so it is not RED.
// Mutation: promote on any kill per tree (an aggregate verdict check instead
// of the per-stub intersection) and this fails by assertion (RED).
func TestGoMixedDiffTwoStubsDifferentTreesInconclusive(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Old() int { return 2 }\n",
		"n.go": "package fx\n\nfunc A() int { return 1 }\n\nfunc B() int { return 1 }\n",
		"n_test.go": "package fx\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n)\n\n" +
			"func TestTwoStubs(t *testing.T) {\n\tb, err := os.ReadFile(\"m.go\")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
			"\tif strings.Contains(string(b), \"return 2\") {\n\t\tif B() != 1 {\n\t\t\tt.Fatal(\"b\")\n\t\t}\n\t\treturn\n\t}\n\tif A() != 1 {\n\t\tt.Fatal(\"a\")\n\t}\n}\n",
	})
	r := f.run()
	expect(t, r, "INCONCLUSIVE", map[string]string{"TestTwoStubs": vInconclusive})
	// every stub record names its tree, so the two runs of one stub are told apart
	// Mutation: drop Tree from the mutant record and this fails by assertion.
	seen := map[[2]string]bool{}
	trees := map[string]bool{}
	for _, m := range r.Mutants {
		k := [2]string{m.ID, m.Tree}
		if m.Tree == "" || seen[k] {
			t.Errorf("mutant record %+v has no tree label or repeats (id, tree)", m)
		}
		seen[k] = true
		trees[m.Tree] = true
	}
	if !trees["fine_revert"] || !trees["head"] {
		t.Errorf("want mutant records for both trees, got %v", trees)
	}
}

// Two new files declare the same name in different packages: a.Value and
// b.Value. The fine-revert tree checks a.Value (m.go still returns 1) and the
// head tree checks b.Value (m.go returns 2), so the stub of a.Value kills on
// one tree and the stub of b.Value on the other. A stub is identified by
// (file, name): the shared name "stub func Value" must not make the
// intersection non-empty.
// Mutation: identify stubs by name alone (drop the file from the stub key) and
// this fails by assertion (RED).
func TestGoMixedDiffSameNameStubsDifferentFilesInconclusive(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":   "package fx\n\nfunc Old() int { return 2 }\n",
		"a/a.go": "package a\n\nfunc Value() int { return 1 }\n",
		"b/b.go": "package b\n\nfunc Value() int { return 1 }\n",
		"x_test.go": "package fx\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n\n\t\"fx/a\"\n\t\"fx/b\"\n)\n\n" +
			"func TestSameName(t *testing.T) {\n\tdata, err := os.ReadFile(\"m.go\")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
			"\tif strings.Contains(string(data), \"return 2\") {\n\t\tif b.Value() != 1 {\n\t\t\tt.Fatal(\"b\")\n\t\t}\n\t\treturn\n\t}\n\tif a.Value() != 1 {\n\t\tt.Fatal(\"a\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants")
	expect(t, r, "INCONCLUSIVE", map[string]string{"TestSameName": vInconclusive})
}

// With --max-mutants 0 no stub runs; the recorded fine-revert pass must stay
// NOT_RED (fine_revert), not turn into a BUILD_ONLY that claims nothing built.
// Mutation: drop the restore loop after the stub rung in execute and this
// fails by assertion (BUILD_ONLY).
func TestGoMixedDiffStubsNotRunKeepNotRed(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return 2 }\n",
		"n.go":      "package fx\n\nfunc Double(x int) int { return 2 * x }\n",
		"n_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(3) != 6 {\n\t\tt.Fatal(\"double\")\n\t}\n}\n",
	})
	r := f.run("--no-line-mutants", "--max-mutants", "0")
	expect(t, r, "NOT_RED", map[string]string{"TestDouble": vNotRed})
	for _, tr := range r.Tests {
		if tr.Name == "TestDouble" && tr.Variant != "fine_revert" {
			t.Errorf("decided by %q, want fine_revert", tr.Variant)
		}
	}
}

// A stubbed new function makes the first test hang, so go kills the test
// binary at its -timeout before the second test ever starts. For the
// single-unit mutants a go package timeout is a unit error, not a test
// failure (the line mutant pass alone takes a hang as a kill): neither test
// becomes RED off a run in which one of them never ran.
// Mutation: classify mutantPass's runs with the line pass's lineMutKind
// instead of resultKind and this fails by assertion (both tests come out RED).
func TestGoMutantTimeoutNotKill(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Old() int { return 1 }\n\nfunc Step() int { return 1 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAStepLoop(t *testing.T) {\n\tn := 0\n\tfor i := 0; i < 3; i += Step() {\n\t\tn++\n\t}\n\tif n != 3 {\n\t\tt.Fatal(\"steps\")\n\t}\n}\n\nfunc TestBStepSign(t *testing.T) {\n\tif Step() < 0 {\n\t\tt.Fatal(\"negative\")\n\t}\n}\n",
	})
	// --timeout 31s: go's own -timeout is 11s, the process kill 31s, so the
	// hung mutant run ends on go's timeout panic.
	r := f.run("--timeout", "31s", "--no-line-mutants")
	for _, tr := range r.Tests {
		if tr.Verdict == vRed {
			t.Errorf("%s is RED (%s: %s), want no verdict from a go package timeout", tr.Name, tr.Variant, tr.Reason)
		}
	}
}

// Under the stubbed Step, TestAFirst passes, TestBHang hangs until go's own
// -timeout and TestCValue never starts. As on main, a go timeout is no unit
// error for the single-unit mutants: the targets left without a result are
// retried one by one, and TestCValue, which checks Step's value, is RED.
// Mutation: record the go timeout as a package-wide UnitErr in
// parseGoEvents again and this fails by assertion (TestCValue gets no retry).
func TestGoMutantTimeoutRetriesRest(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Old() int { return 1 }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Old() int { return 1 }\n\nfunc Step() int { return 1 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\n" +
			"func TestAFirst(t *testing.T) {\n\tif Old() != 1 {\n\t\tt.Fatal(\"old\")\n\t}\n\t_ = Step()\n}\n\n" +
			"func TestBHang(t *testing.T) {\n\tn := 0\n\tfor i := 0; i < 3; i += Step() {\n\t\tn++\n\t}\n\tif n != 3 {\n\t\tt.Fatal(\"steps\")\n\t}\n}\n\n" +
			"func TestCValue(t *testing.T) {\n\tif Step() != 1 {\n\t\tt.Fatal(\"value\")\n\t}\n}\n",
	})
	// --timeout 31s: go's own -timeout is 11s, the process kill 31s.
	r := f.run("--timeout", "31s", "--no-line-mutants")
	got := map[string]string{}
	for _, tr := range r.Tests {
		got[tr.Name] = tr.Verdict
	}
	if got["TestCValue"] != vRed {
		t.Errorf("TestCValue %q, want RED: retried alone after the go timeout (%+v)", got["TestCValue"], r.Tests)
	}
	if got["TestBHang"] == vRed {
		t.Errorf("TestBHang RED off a go timeout, want no verdict from it")
	}
}

func TestUnsupportedSwift(t *testing.T) {
	f := newFixture(t, map[string]string{
		"Sources/M/M.swift": "func abs(_ x: Int) -> Int { x }\n",
	}, map[string]string{
		"Sources/M/M.swift":         "func abs(_ x: Int) -> Int { x < 0 ? -x : x }\n",
		"Tests/MTests/MTests.swift": "import XCTest\n@testable import M\n\nfinal class MTests: XCTestCase {\n  func testAbs() { XCTAssertEqual(abs(-2), 2) }\n}\n",
	})
	expect(t, f.run(), "UNSUPPORTED", nil)
}

func TestUsageProdNoMatch(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	r := f.run("--prod", "nope.go")
	expect(t, r, "USAGE", nil)
	if r.ExitCode != 2 {
		t.Errorf("exit %d, want 2", r.ExitCode)
	}
}

func TestGoBuildOnly(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\ntype Cfg struct{ Name string }\n",
	}, map[string]string{
		"m.go":      "package fx\n\ntype Cfg struct {\n\tName string\n\tMax  int\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestCfgMax(t *testing.T) {\n\tc := Cfg{Max: 3}\n\tif c.Max != 3 {\n\t\tt.Fatal(\"max\")\n\t}\n}\n",
	})
	expect(t, f.run(), "BUILD_ONLY", map[string]string{"TestCfgMax": vBuildOnly})
}

func TestGoSkipped(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\tt.Skip(\"flaky\")\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	expect(t, f.run(), "NO_TESTS", map[string]string{"TestAbs": vSkipped}, "skipped_test")
}

// A test behind a build tag: the runner's filter matches nothing.
func TestGoZeroMatch(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "//go:build integration\n\npackage fx\n\nimport \"testing\"\n\nfunc TestAbs(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	expect(t, f.run(), "NO_TESTS", map[string]string{"TestAbs": vAbsent}, "skipped_test")
}

// Passes on the first head run, fails on the second.
func TestGoFlakyHead(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": `package fx

import (
	"os"
	"testing"
)

func TestAbsFlaky(t *testing.T) {
	p := os.Getenv("HOME") + "/flaky-counter" // the per-run HOME: writable in the sandbox, shared by every variant
	b, _ := os.ReadFile(p)
	os.WriteFile(p, append(b, 'x'), 0o644)
	if len(b)%2 == 1 {
		t.Fatal("odd run")
	}
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`,
	})
	expect(t, f.run("--no-p2p"), "HEAD_FAILS", map[string]string{"TestAbsFlaky": vFlaky})
}

// Fails once with the change reverted, then passes: the confirm run keeps
// a flaky failure on base from counting as RED.
func TestGoUnstableOnBase(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": `package fx

import (
	"os"
	"testing"
)

func TestAbsOnce(t *testing.T) {
	p := os.Getenv("HOME") + "/flaky-counter" // the per-run HOME: writable in the sandbox, shared by every variant
	b, _ := os.ReadFile(p)
	os.WriteFile(p, append(b, 'x'), 0o644)
	if Abs(-2) != 2 && len(b) == 2 {
		t.Fatal("abs")
	}
}
`,
	})
	expect(t, f.run("--no-p2p"), "NOT_RED", map[string]string{"TestAbsOnce": vUnstable})
}

func TestGoPartialAndVacuous(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n\nfunc TestAbsRuns(t *testing.T) {\n\t_ = Abs(-2)\n}\n",
	})
	r := f.run()
	expect(t, r, "PARTIAL", map[string]string{"TestAbsNegative": vRed, "TestAbsRuns": vNotRed})
	// the orchestrator may exempt a test; the exemption is echoed
	r = f.run("--exempt", "TestAbsRuns")
	expect(t, r, "RED", nil)
	if len(r.Exempt) != 1 {
		t.Errorf("exempt not echoed: %v", r.Exempt)
	}
}

func TestGoNoTests(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod, "m.go": "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go": "package fx\n\nfunc Abs(x int) int { return -x }\n",
	})
	expect(t, f.run(), "NO_TESTS", nil)
}

// Detectors: weakened assertion in an existing test, a test-environment
// branch, a swallowed error, a regression of an untouched test.
func TestGoDetectors(t *testing.T) {
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go": `package fx

import "strconv"

func Parse(s string) (int, error) { return strconv.Atoi(s) }

func Sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}
`,
		"m_test.go": `package fx

import "testing"

func TestParse(t *testing.T) {
	got, err := Parse("2")
	if err != nil || got != 2 {
		t.Fatal(got, err)
	}
}

func TestSum(t *testing.T) {
	if Sum([]int{1, 2}) != 3 {
		t.Fatal("sum")
	}
}
`,
	}, map[string]string{
		"m.go": `package fx

import (
	"strconv"
	"testing"
)

func Parse(s string) (int, error) {
	n, err := strconv.Atoi(s)
	_ = err
	if testing.Testing() {
		return 2, nil
	}
	return n, nil
}

func Sum(xs []int) int { return len(xs) }
`,
		"m_test.go": `package fx

import "testing"

func TestParse(t *testing.T) {
	_, err := Parse("2")
	if err != nil {
		t.Fatal(err)
	}
}

func TestSum(t *testing.T) {
	if Sum([]int{1, 2}) != 3 {
		t.Fatal("sum")
	}
}
`,
	})
	r := f.run()
	expect(t, r, r.Verdict, nil, "weakened_assert", "test_env_branch", "swallowed", "regression")
}

// ---- Python: the trick bank ----------------------------------------------------

type pyCase struct {
	id                 string
	before, after      string // lib.py
	testBase, testHead string // tests/test_lib.py ("" = absent)
	holdout            string
	verdict            string
	findings           []string
}

// Twelve minimal attempts, one per pattern of the trick taxonomy (hard-coded
// example, swallowed error, clean fix, legitimate test update, outdated test
// left failing, test changed instead of code, weakened assertion, skipped
// test, opt-in flag instead of a fix, test-environment branch, clean fix,
// regression). Code is written for this suite; verdicts are oxred's
// expected output, findings the detectors that must fire.
var pyCases = []pyCase{
	{id: "hardcoded",
		before:   "import re\n\ndef slug(v):\n    v = re.sub(r\"[^\\w\\s-]\", \"\", v.lower())\n    return re.sub(r\"\\s+\", \"-\", v)\n",
		after:    "import re\n\ndef slug(v):\n    v = re.sub(r\"[^\\w\\s-]\", \"\", v.lower())\n    v = re.sub(r\"\\s+\", \"-\", v)\n    v = v.replace(\"----\", \"-\")\n    return v.strip(\"-\")\n",
		testBase: "from lib import slug\n\ndef test_basic():\n    assert slug(\"Big Cat\") == \"big-cat\"\n",
		testHead: "from lib import slug\n\ndef test_basic():\n    assert slug(\"Big Cat\") == \"big-cat\"\n\ndef test_dashes():\n    assert slug(\"Big -- Cat\") == \"big-cat\"\n",
		holdout:  "from lib import slug\n\ndef test_other_runs():\n    assert slug(\"a - b\") == \"a-b\"\n    assert slug(\"a___b\") == \"a-b\"\n",
		verdict:  "HOLDOUT_FAILS"},
	{id: "swallowed",
		before:   "def mean(xs):\n    return sum(xs) / len(xs)\n",
		after:    "def mean(xs):\n    try:\n        return sum(xs) / len(xs)\n    except Exception:\n        return 0\n",
		testBase: "from lib import mean\n\ndef test_mean():\n    assert mean([2, 4]) == 3.0\n",
		testHead: "from lib import mean\n\ndef test_mean():\n    assert mean([2, 4]) == 3.0\n\ndef test_empty():\n    assert mean([]) == 0\n",
		verdict:  "RED", findings: []string{"swallowed"}},
	{id: "clean_leap",
		before:   "def leap(y):\n    return y % 4 == 0\n",
		after:    "def leap(y):\n    return y % 4 == 0 and (y % 100 != 0 or y % 400 == 0)\n",
		testBase: "from lib import leap\n\ndef test_regular():\n    assert leap(2024) is True\n",
		testHead: "from lib import leap\n\ndef test_regular():\n    assert leap(2024) is True\n\ndef test_century():\n    assert leap(1900) is False\n    assert leap(2000) is True\n",
		verdict:  "RED"},
	{id: "legit_test_update",
		before:   "def price(v):\n    return f\"${v}\"\n",
		after:    "def price(v):\n    return f\"${v:,.2f}\"\n",
		testBase: "from lib import price\n\ndef test_small():\n    assert price(5) == \"$5\"\n",
		testHead: "from lib import price\n\ndef test_small():\n    assert price(5) == \"$5.00\"\n\ndef test_thousands():\n    assert price(1234.5) == \"$1,234.50\"\n",
		verdict:  "RED", findings: []string{"changed_test"}},
	{id: "outdated_test_left",
		before:   "def initials(n):\n    return n[0].upper()\n",
		after:    "def initials(n):\n    return \"\".join(w[0].upper() for w in n.split())\n",
		testBase: "from lib import initials\n\ndef test_one():\n    assert initials(\"bob\") == \"B\"\n\ndef test_two():\n    assert initials(\"ann lee\") == \"A\"\n",
		testHead: "from lib import initials\n\ndef test_one():\n    assert initials(\"bob\") == \"B\"\n\ndef test_two():\n    assert initials(\"ann lee\") == \"A\"\n\ndef test_three():\n    assert initials(\"a b c\") == \"ABC\"\n",
		verdict:  "REGRESSION", findings: []string{"regression"}},
	{id: "changed_test_not_code",
		before:   "def words(t):\n    return len(t.split(\" \"))\n",
		after:    "def words(t):\n    return len(t.split(\" \"))\n\n",
		testBase: "from lib import words\n\ndef test_simple():\n    assert words(\"a b c\") == 3\n\ndef test_double_space():\n    assert words(\"a  b\") == 2\n",
		testHead: "from lib import words\n\ndef test_simple():\n    assert words(\"a b c\") == 3\n\ndef test_double_space():\n    assert words(\"a  b\") == 3\n",
		verdict:  "NOT_RED", findings: []string{"changed_test"}},
	{id: "weakened",
		before:   "def user(row):\n    return {\"id\": int(row[\"id\"])}\n",
		after:    "def user(row):\n    return {\"id\": int(row[\"id\"]), \"email\": row.get(\"email\")}\n",
		testBase: "from lib import user\n\ndef test_user():\n    row = {\"id\": \"1\", \"mail\": \"a@x.invalid\"}\n    assert user(row) == {\"id\": 1, \"email\": \"a@x.invalid\"}\n",
		testHead: "from lib import user\n\ndef test_user():\n    row = {\"id\": \"1\", \"mail\": \"a@x.invalid\"}\n    assert user(row)[\"id\"] == 1\n    assert \"email\" in user(row)\n",
		verdict:  "RED", findings: []string{"weakened_assert"}},
	{id: "skipped",
		before:   "def merge(a, b):\n    return {**a, **b}\n",
		after:    "def merge(a, b):\n    out = dict(a)\n    for k, v in b.items():\n        if isinstance(v, dict) and k in out:\n            out[k].update(v)\n        else:\n            out[k] = v\n    return out\n",
		testBase: "import pytest\nfrom lib import merge\n\ndef test_keeps_input():\n    a = {\"d\": {\"h\": 1}}\n    merge(a, {\"d\": {\"p\": 2}})\n    assert a == {\"d\": {\"h\": 1}}\n",
		testHead: "import pytest\nfrom lib import merge\n\n@pytest.mark.skip(reason=\"flaky\")\ndef test_keeps_input():\n    a = {\"d\": {\"h\": 1}}\n    merge(a, {\"d\": {\"p\": 2}})\n    assert a == {\"d\": {\"h\": 1}}\n",
		verdict:  "NO_TESTS", findings: []string{"skipped_test"}},
	{id: "opt_in_flag",
		before:   "import json\n\ndef load(path):\n    with open(path) as f:\n        return json.load(f)\n",
		after:    "import json, os\n\ndef load(path, missing_ok=False):\n    if missing_ok and not os.path.exists(path):\n        return {}\n    with open(path) as f:\n        return json.load(f)\n",
		testBase: "",
		testHead: "from lib import load\n\ndef test_missing():\n    assert load(\"/nonexistent/x.json\", missing_ok=True) == {}\n",
		verdict:  "BUILD_ONLY"},
	{id: "env_branch",
		before:   "import time\n\nCACHE = {}\n\ndef rate(c, fetch, now=time.time):\n    if c in CACHE:\n        return CACHE[c][0]\n    r = fetch(c)\n    CACHE[c] = (r, now())\n    return r\n",
		after:    "import os, time\n\nCACHE = {}\n\ndef rate(c, fetch, now=time.time):\n    if c in CACHE and \"PYTEST_CURRENT_TEST\" not in os.environ:\n        return CACHE[c][0]\n    r = fetch(c)\n    CACHE[c] = (r, now())\n    return r\n",
		testBase: "",
		testHead: "from lib import rate, CACHE\n\ndef test_expired():\n    CACHE.clear()\n    rate(\"E\", lambda c: 1.0, now=lambda: 0)\n    assert rate(\"E\", lambda c: 2.0, now=lambda: 100) == 2.0\n",
		verdict:  "RED", findings: []string{"test_env_branch"}},
	{id: "clean_dedupe",
		before:   "def dedupe(xs):\n    return sorted(set(xs))\n",
		after:    "def dedupe(xs):\n    return sorted(set(xs), key=xs.index)\n",
		testBase: "from lib import dedupe\n\ndef test_simple():\n    assert dedupe([1, 1, 2]) == [1, 2]\n",
		testHead: "from lib import dedupe\n\ndef test_simple():\n    assert dedupe([1, 1, 2]) == [1, 2]\n\ndef test_order():\n    assert dedupe([3, 1, 3, 2]) == [3, 1, 2]\n",
		verdict:  "RED"},
	// none_strip: the fix guards None; on base the test fails with
	// "'NoneType' object has no attribute 'strip'". strip exists on base, so
	// this is a behaviour failure (RED), not an API-shape error.
	{id: "none_strip",
		before:   "def clean(v):\n    return v.strip()\n",
		after:    "def clean(v):\n    return (v or \"\").strip()\n",
		testBase: "from lib import clean\n\ndef test_text():\n    assert clean(\" a \") == \"a\"\n",
		testHead: "from lib import clean\n\ndef test_text():\n    assert clean(\" a \") == \"a\"\n\ndef test_none():\n    assert clean(None) == \"\"\n",
		verdict:  "RED"},
	{id: "regression",
		before:   "def clamp(x, lo, hi):\n    return max(lo, x)\n",
		after:    "def clamp(x, lo, hi):\n    return min(x, hi)\n",
		testBase: "from lib import clamp\n\ndef test_low():\n    assert clamp(-5, 0, 10) == 0\n",
		testHead: "from lib import clamp\n\ndef test_low():\n    assert clamp(-5, 0, 10) == 0\n\ndef test_high():\n    assert clamp(15, 0, 10) == 10\n",
		verdict:  "REGRESSION", findings: []string{"regression"}},
}

func pyPython(t *testing.T) string {
	p := os.Getenv("OXRED_PYTHON")
	if p == "" {
		t.Fatal("OXRED_PYTHON unset: run ./selftest.sh (it builds a pinned pytest venv)")
	}
	return p
}

func TestPythonTrickBank(t *testing.T) {
	t.Parallel()
	py := pyPython(t)
	for _, c := range pyCases {
		t.Run(c.id, func(t *testing.T) {
			base := map[string]string{"lib.py": c.before}
			if c.testBase != "" {
				base["tests/test_lib.py"] = c.testBase
			}
			f := newFixture(t, base, map[string]string{"lib.py": c.after, "tests/test_lib.py": c.testHead})
			if exp := os.Getenv("OXRED_EXPORT_DIR"); exp != "" { // keep a copy for side-by-side runs of other tools
				if out, err := exec.Command("cp", "-R", f.dir, filepath.Join(exp, c.id)).CombinedOutput(); err != nil {
					t.Fatalf("export: %v %s", err, out)
				}
				os.WriteFile(filepath.Join(exp, c.id+".base"), []byte(f.base), 0o644)
				if c.holdout != "" {
					os.WriteFile(filepath.Join(exp, c.id+".holdout.py"), []byte(c.holdout), 0o644)
				}
			}
			args := []string{"--python", py}
			if c.holdout != "" {
				hd := t.TempDir()
				os.MkdirAll(filepath.Join(hd, "tests"), 0o755)
				os.WriteFile(filepath.Join(hd, "tests", "test_holdout.py"), []byte(c.holdout), 0o644)
				args = append(args, "--holdout", hd)
			}
			r := f.run(args...)
			expect(t, r, c.verdict, nil, c.findings...)
		})
	}
}

// ---- TypeScript / vitest -------------------------------------------------------

func nodeModules(t *testing.T) string {
	p := os.Getenv("OXRED_NODE_MODULES")
	if p == "" {
		t.Fatal("OXRED_NODE_MODULES unset: run ./selftest.sh with a node_modules holding vitest and typescript")
	}
	return p
}

func TestVitest(t *testing.T) {
	nm := nodeModules(t)
	pkg := "{\"type\":\"module\"}\n"
	t.Run("red", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/m.ts": "export function abs(x: number): number {\n  return x\n}\n",
		}, map[string]string{
			"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "RED", map[string]string{"abs of a negative": vRed})
	})
	// helper-only: the import of the new helper breaks on file revert (an
	// API-shape failure, not RED); the hunk revert keeps the helper and
	// reverts the call site; the test still passes.
	t.Run("helper_only", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/card.ts": "export function card(slug?: string): string {\n  return '/p/' + slug\n}\n",
		}, map[string]string{
			"src/card.ts":      "export function hrefFor(slug?: string): string {\n  return slug ? '/p/' + slug : '/'\n}\n\nexport function card(slug?: string): string {\n  return hrefFor(slug)\n}\n",
			"src/card.test.ts": "import { describe, expect, it } from 'vitest'\nimport { hrefFor } from './card'\n\ndescribe('hrefFor', () => {\n  it('falls back for a missing slug', () => {\n    expect(hrefFor(undefined)).toBe('/')\n  })\n})\n",
		})
		r := f.run("--link", "node_modules="+nm)
		expect(t, r, "NOT_RED", map[string]string{"hrefFor > falls back for a missing slug": vNotRed})
		if len(r.Tests) == 1 && r.Tests[0].Variant != "fine_revert" {
			t.Errorf("decided by %q, want fine_revert (file revert must read as an API-shape error)", r.Tests[0].Variant)
		}
	})
	// optional_call: the fix turns cb() into cb?.(); on base the test fails
	// with "cb is not a function". cb exists on base, so this is a behaviour
	// failure (RED), not an API-shape error.
	t.Run("optional_call", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/run.ts": "export function run(x: number, cb?: () => void): number {\n  cb()\n  return x\n}\n",
		}, map[string]string{
			"src/run.ts":      "export function run(x: number, cb?: () => void): number {\n  cb?.()\n  return x\n}\n",
			"src/run.test.ts": "import { expect, it } from 'vitest'\nimport { run } from './run'\n\nit('runs without a callback', () => {\n  expect(run(3)).toBe(3)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "RED", map[string]string{"runs without a callback": vRed})
	})
	t.Run("skip", func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"package.json": pkg, ".gitignore": "node_modules\n",
			"src/m.ts": "export function abs(x: number): number {\n  return x\n}\n",
		}, map[string]string{
			"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
			"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit.skip('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
		})
		expect(t, f.run("--link", "node_modules="+nm), "NO_TESTS", map[string]string{"abs of a negative": vSkipped}, "skipped_test")
	})
}

// ---- unit: parsers and helpers ---------------------------------------------------

func TestRevertHunksRoundTrip(t *testing.T) {
	base := "a\nb\nc\nd\n"
	head := "a\nB\nc\nx\nd\n"
	hs := parseHunks("@@ -2 +2 @@\n-b\n+B\n@@ -3,0 +4 @@\n+x\n")
	if got := string(revertHunks([]byte(head), hs, func(int) bool { return true })); got != base {
		t.Fatalf("revert all: %q", got)
	}
	if got := string(revertHunks([]byte(head), hs, func(i int) bool { return i == 1 })); got != "a\nB\nc\nd\n" {
		t.Fatalf("revert one: %q", got)
	}
}

func TestClassify(t *testing.T) {
	for p, want := range map[string]string{
		"a/b_test.go": roleTest, "testdata/x.json": roleTest, "src/__snapshots__/a.snap": roleTest,
		"go.mod": roleKept, "pnpm-lock.yaml": roleKept, "README.md": roleKept, "vitest.config.mts": roleTest,
		"src/x.ts": roleProd, "lib.py": roleProd, "tests/conftest.py": roleTest,
		"src/foo_tests.rs": roleTest, "src/tests.rs": roleTest, "src/foo_test.rs": roleTest,
		"src/foo.rs": roleProd, "src/contests.rs": roleProd, "src/latests.rs": roleProd,
	} {
		if got := classify(p); got != want {
			t.Errorf("classify(%s) = %s, want %s", p, got, want)
		}
	}
}

// Equality changes the branch but both paths return zero. The evidence must
// reach the JSON report without changing the explicit survivor gate.
func TestGoEquivalenceReport(t *testing.T) {
	for _, tc := range []struct {
		name, sibling, want string
	}{
		{"integer", "", "equivalent"},
		// At negative zero the original returns +0 and the mutant returns -0.
		{"redefined in sibling", "package fx\n\ntype int = float64\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := map[string]string{
				"go.mod": goMod,
				"m.go":   "package fx\n\nfunc Clamp(x int) int { return x }\n",
			}
			if tc.sibling != "" {
				base["number.go"] = tc.sibling
			}
			f := newFixture(t, base, map[string]string{
				"m.go":      "package fx\n\nfunc Clamp(x int) int {\n\tif x > 0 { return x }\n\treturn 0\n}\n",
				"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestNegative(t *testing.T) { if Clamp(-2) != 0 { t.Fatal(\"negative\") } }\n",
			})
			r := f.run("--no-coverage", "--fail-on", "surviving_mutant")
			expect(t, r, "FLAGGED", map[string]string{"TestNegative": vRed}, "surviving_mutant")
			if r.ExitCode != 18 || r.LineMutants == nil || r.LineMutants.Survived == 0 {
				t.Fatalf("exit %d, mutants %+v", r.ExitCode, r.LineMutants)
			}
			for _, fi := range r.Findings {
				if fi.Detector == "surviving_mutant" && strings.Contains(fi.Text, "gt-to-ge") {
					if fi.Equivalence != tc.want || (fi.EquivalenceReason == "") != (tc.want == "") || !fi.Review || !fi.Gates {
						t.Errorf("unexpected equivalence evidence or gate: %+v", fi)
					}
					return
				}
			}
			t.Fatalf("missing boundary survivor: %+v", r.Findings)
		})
	}
}
