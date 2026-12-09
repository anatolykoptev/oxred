// SPDX-License-Identifier: Apache-2.0

package main

// A vitest run whose clone lacks the node_modules of the test's own package
// (a pnpm workspace package, a SvelteKit subproject) dies at collection before
// any test runs. That is an environment failure: INCONCLUSIVE naming the
// package and the --link flag, never a HEAD_FAILS that reads like a test
// defect. A relative import the code itself breaks stays HEAD_FAILS.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const wsPkg = "{\"type\":\"module\"}\n"

// wsFixture: root package plus a web/ package. The caller's checkout (f.dir)
// has web/node_modules holding fx-dep and fx-config, which the clone never
// has unless linked. The head adds web/src/m.test.ts built by test().
func wsFixture(t *testing.T, tsconfig, test string) (*fixture, string) {
	t.Helper()
	base := map[string]string{
		"package.json":     wsPkg,
		".gitignore":       "node_modules\n",
		"web/package.json": wsPkg,
		"web/src/m.ts":     "export function abs(x: number): number {\n  return x\n}\n",
	}
	if tsconfig != "" {
		base["web/tsconfig.json"] = tsconfig
	}
	f := newFixture(t, base, map[string]string{
		"web/src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"web/src/m.test.ts": test,
	})
	wnm := filepath.Join(f.dir, "web", "node_modules")
	for pkg, files := range map[string]map[string]string{
		"fx-dep":    {"package.json": "{\"name\":\"fx-dep\",\"type\":\"module\",\"main\":\"index.js\"}\n", "index.js": "export const one = 1\n"},
		"fx-config": {"package.json": "{\"name\":\"fx-config\"}\n", "tsconfig.json": "{\"compilerOptions\":{\"strict\":true}}\n"},
	} {
		for name, c := range files {
			p := filepath.Join(wnm, pkg, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f, wnm
}

const wsTest = "import { expect, it } from 'vitest'\nimport { one } from 'fx-dep'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2) * one).toBe(2)\n})\n"

// Mutation: make vitestEnvReason return "" and this fails by assertion
// (HEAD_FAILS instead of INCONCLUSIVE).
func TestVitestMissingDepsInconclusive(t *testing.T) {
	nm := nodeModules(t)
	f, wnm := wsFixture(t, "", wsTest)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "INCONCLUSIVE", map[string]string{"abs of a negative": vInconclusive})
	if r.ExitCode != 19 {
		t.Errorf("exit %d, want 19", r.ExitCode)
	}
	if len(r.Tests) == 1 {
		for _, want := range []string{"fx-dep", "--link web/node_modules[=SRC]"} {
			if !strings.Contains(r.Tests[0].Reason, want) {
				t.Errorf("reason %q does not contain %q", r.Tests[0].Reason, want)
			}
		}
	}
	// the hint works: linking the package's node_modules gives a verdict
	r = f.run("--link", "node_modules="+nm, "--link", "web/node_modules="+wnm)
	expect(t, r, "RED", map[string]string{"abs of a negative": vRed})
}

// A tsconfig that extends a package of web/node_modules: "Tsconfig not
// found" at collection while the clone lacks web/node_modules.
func TestVitestMissingTsconfigInconclusive(t *testing.T) {
	nm := nodeModules(t)
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, wnm := wsFixture(t, "{\"extends\":\"fx-config/tsconfig.json\"}\n", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "INCONCLUSIVE", map[string]string{"abs of a negative": vInconclusive})
	if len(r.Tests) == 1 && !strings.Contains(r.Tests[0].Reason, "--link web/node_modules[=SRC]") {
		t.Errorf("reason %q has no --link hint", r.Tests[0].Reason)
	}
	r = f.run("--link", "node_modules="+nm, "--link", "web/node_modules="+wnm)
	expect(t, r, "RED", map[string]string{"abs of a negative": vRed})
}

// The code's own broken relative import is not an environment gap.
func TestVitestMissingRelativeImportHeadFails(t *testing.T) {
	nm := nodeModules(t)
	test := strings.Replace(strings.Replace(wsTest, "'./m'", "'./nope'", 1), "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, _ := wsFixture(t, "", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}
