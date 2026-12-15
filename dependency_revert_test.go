// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"
)

func TestGoDependencyRevert(t *testing.T) {
	const mod = goMod + `
require (
	example.invalid/ui v1.0.0
)

replace example.invalid/ui v1.0.0 => ./old
replace example.invalid/ui v1.1.0 => ./next
`
	const tests = `package fx

import (
	"os"
	"testing"
)

func TestRender(t *testing.T) {
	if Render() != "<old>" { t.Fatal("markup") }
}

func want() string { return "<old>" }

func TestHelper(t *testing.T) {
	if Render() != want() { t.Fatal("helper") }
}

func TestOther(t *testing.T) {
	if b, err := os.ReadFile("testdata/go.sum"); err != nil || string(b) != "old sum" { t.Fatal("fixture") }
}
`
	const api = `package api

import (
	"testing"
	"example.invalid/ui"
)

func TestAPI(t *testing.T) {
	if ui.Render() == "" { t.Fatal("empty") }
}
`
	base := map[string]string{
		"go.mod":          mod,
		"testdata/go.sum": "old sum",
		"nested/go.mod":   goMod,
		"old/go.mod":      "module example.invalid/ui\n\ngo 1.22\n",
		"old/ui.go":       "package ui\nfunc Render() string { return \"<old>\" }\n",
		"next/go.mod":     "module example.invalid/ui\n\ngo 1.22\n",
		"next/ui.go":      "package ui\nfunc Render() string { return \"<new>\" }\nfunc Extra() string { return Render() }\n",
		"m.go":            "package fx\nimport \"example.invalid/ui\"\nfunc Render() string { return ui.Render() }\n",
		"m_test.go":       tests,
		"api/api_test.go": api,
	}
	head := map[string]string{
		"testdata/go.sum": "new sum",
		"nested/go.mod":   "require (",
		"go.mod":          strings.Replace(mod, "v1.0.0", "v1.1.0", 1),
		"m.go":            strings.Replace(base["m.go"], "ui.Render()", "ui.Extra()", 1),
		"m_test.go": strings.NewReplacer("<old>", "<new>", "old sum", "new sum").Replace(tests) + `
func TestNew(t *testing.T) {
	if Render() != "<new>" { t.Fatal("new") }
}
`,
		"api/api_test.go": strings.Replace(api, "ui.Render()", "ui.Extra()", 1),
	}
	r := newFixture(t, base, head).run("--no-line-mutants", "--no-coverage")
	if !slices.ContainsFunc(r.Tried, func(a tried) bool {
		return a.Variant == "dependency_revert" && strings.Contains(a.Result, "cannot parse head nested/go.mod")
	}) {
		t.Errorf("missing manifest diagnostic: %+v", r.Tried)
	}
	expect(t, r, "PARTIAL", map[string]string{
		"TestRender": vRed, "TestHelper": vRed, "TestOther": vNotRed, "TestNew": vNotRed, "TestAPI": vNotRed,
	})
	for _, tr := range r.Tests {
		switch tr.Name {
		case "TestRender", "TestHelper":
			if tr.Variant != "dependency_revert example.invalid/ui" || len(tr.Base) != 3 ||
				tr.Base[0].O != oPass || tr.Base[1].O != oFail || tr.Base[2].O != oFail ||
				tr.Base[2].Variant != "dependency_revert#confirm" {
				t.Errorf("%s: %s %+v", tr.Name, tr.Variant, tr.Base)
			}
		case "TestOther", "TestAPI", "TestNew":
			if tr.Variant != "file_revert" || (tr.Name == "TestNew" && len(tr.Base) != 1) ||
				(tr.Name == "TestAPI" && (len(tr.Base) != 2 || tr.Base[1].O != oError)) {
				t.Errorf("%s: %s %+v", tr.Name, tr.Variant, tr.Base)
			}
		}
	}

	// A new requirement alone must leave the original run sequence intact.
	base["testdata/go.mod"], head["testdata/go.mod"] = mod, head["go.mod"]
	base["go.mod"] = head["go.mod"]
	head["go.mod"] += "\nrequire example.invalid/extra v1.0.0\nreplace example.invalid/extra => ./old\n"
	r = newFixture(t, base, head).run("--no-line-mutants", "--no-coverage")
	expect(t, r, "NOT_RED", map[string]string{"TestRender": vNotRed})
	for _, run := range r.Runs {
		if strings.HasPrefix(run.Variant, "dependency_revert") {
			t.Errorf("unexpected run for a new requirement: %s", run.Variant)
		}
	}
}
