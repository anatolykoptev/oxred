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
	"strconv"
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
	nm := oldViteTsconfigNM(t, nodeModules(t))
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

// A bare import that the caller's checkout does not resolve either (mistyped,
// or never declared) is the code's own defect: linking cannot repair it.
// Mutation: drop the caller-side check in vitestEnvReason and this fails by
// assertion (INCONCLUSIVE instead of HEAD_FAILS).
func TestVitestUndeclaredImportHeadFails(t *testing.T) {
	nm := nodeModules(t)
	test := strings.Replace(wsTest, "'fx-dep'", "'fx-dpe'", 1)
	f, _ := wsFixture(t, "", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}

// A mistyped relative tsconfig extends is a path the code got wrong, even
// while web/node_modules is missing from the clone: vitest prints it as
// 'web/tsconfig.bsae.json', which no node_modules of the caller resolves.
// Mutation: drop the caller-side check in vitestEnvReason and this fails by
// assertion.
func TestVitestRelativeTsconfigTypoHeadFails(t *testing.T) {
	nm := oldViteTsconfigNM(t, nodeModules(t))
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, _ := wsFixture(t, "{\"extends\":\"./tsconfig.bsae.json\"}\n", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}

// The two head runs are judged apart: a missing-dependency error in one and
// an assertion failure in the other is a genuine head failure, not an
// environment gap. A stub vitest (first run: collection error, second run:
// failed assertion) drives it; the dependency is real in the caller's
// checkout, so the first run alone would be INCONCLUSIVE.
// Mutation: accept one env match again (either run) in execute and this
// fails by assertion (INCONCLUSIVE).
func TestVitestMixedHeadRunsHeadFails(t *testing.T) {
	real := nodeModules(t)
	stubNM := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(filepath.Join(stubNM, "vitest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "typescript"), filepath.Join(stubNM, "typescript")); err != nil {
		t.Fatal(err)
	}
	stub := `import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
const out = process.argv.find((a) => a.startsWith('--outputFile=')).slice('--outputFile='.length)
const file = path.resolve(process.cwd(), process.argv[process.argv.length - 1])
const marker = path.join(os.tmpdir(), 'oxred-stub-first-run')
const first = !fs.existsSync(marker)
fs.writeFileSync(marker, 'x')
const res = first
  ? { name: file, status: 'failed', message: "Error: Cannot find package 'fx-dep' imported from " + file, assertionResults: [] }
  : { name: file, status: 'failed', message: '', assertionResults: [{ ancestorTitles: [], title: 'abs of a negative', status: 'failed', failureMessages: ['AssertionError: expected -2 to be 2'] }] }
fs.writeFileSync(out, JSON.stringify({ testResults: [res] }))
process.exit(1)
`
	if err := os.WriteFile(filepath.Join(stubNM, "vitest", "vitest.mjs"), []byte(stub), 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := wsFixture(t, "", wsTest)
	r := f.run("--link", "node_modules="+stubNM)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}

// A typo in the path inside an installed package: the package resolves in the
// caller's checkout, the file does not, so linking cannot repair it.
// Mutation: check only the package dir (not the full target) in
// vitestEnvReason and this fails by assertion (INCONCLUSIVE).
func TestVitestTsconfigTargetTypoHeadFails(t *testing.T) {
	nm := oldViteTsconfigNM(t, nodeModules(t))
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, _ := wsFixture(t, "{\"extends\":\"fx-config/tsconfg.json\"}\n", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}

// Issue #19's repro: `Failed to load tsconfig '$app/tsconfig': Tsconfig not
// found` while the clone has no node_modules for the subproject (web/). An
// alias names no package, so nothing shows the missing link is the cause (a
// mistyped alias fails the same way): HEAD_FAILS, with the reason hinting at
// the --link.
// Mutation: drop the vitestAliasHint call in execute and this fails by
// assertion (no hint); make an alias an environment gap in vitestEnvReason
// and it fails by assertion (INCONCLUSIVE).
func TestVitestAliasTsconfigMissingNodeModulesHeadFailsWithHint(t *testing.T) {
	nm := oldViteTsconfigNM(t, nodeModules(t))
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, _ := wsFixture(t, "{\"extends\":\"$app/tsconfig\"}\n", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
	if len(r.Tests) == 1 && !strings.Contains(r.Tests[0].Reason, "a missing link may be the cause (--link web/node_modules[=SRC])") {
		t.Errorf("reason %q has no --link hint", r.Tests[0].Reason)
	}
}

// The same alias with web/node_modules present in the clone still fails
// (HEAD_FAILS) and carries no link hint: there is no gap to point at.
// Mutation: hint on any alias (drop the clone-side node_modules check in
// vitestAliasHint) and this fails by assertion.
func TestVitestAliasTsconfigWithNodeModulesHeadFails(t *testing.T) {
	nm := oldViteTsconfigNM(t, nodeModules(t))
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, wnm := wsFixture(t, "{\"extends\":\"$app/tsconfig\"}\n", test)
	r := f.run("--link", "node_modules="+nm, "--link", "web/node_modules="+wnm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
	if len(r.Tests) == 1 && strings.Contains(r.Tests[0].Reason, "--link") {
		t.Errorf("reason %q hints at a link although web/node_modules is linked", r.Tests[0].Reason)
	}
}

// A directory named like the tsconfig target is no config file: linking it
// cannot supply one.
// Mutation: accept directories in the target check (fileExists for
// regularFile) and this fails by assertion (INCONCLUSIVE).
func TestVitestTsconfigTargetDirectoryHeadFails(t *testing.T) {
	nm := oldViteTsconfigNM(t, nodeModules(t))
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, wnm := wsFixture(t, "{\"extends\":\"fx-dir/tsconfig.json\"}\n", test)
	if err := os.MkdirAll(filepath.Join(wnm, "fx-dir", "tsconfig.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "HEAD_FAILS", map[string]string{"abs of a negative": vHeadFails})
}

// The only gap is an explicit --link whose source lacks the dependency: the
// gap still classifies the run as an environment failure, and the hint says
// to replace that link's source instead of repeating the flag.
// Mutation: drop a gap whose link the caller already gave (the old
// classification predicate) and this fails by assertion (HEAD_FAILS).
func TestVitestIncompleteExplicitLinkInconclusive(t *testing.T) {
	nm := nodeModules(t)
	f, _ := wsFixture(t, "", wsTest)
	thin := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(thin, 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.run("--link", "node_modules="+nm, "--link", "web/node_modules="+thin)
	expect(t, r, "INCONCLUSIVE", map[string]string{"abs of a negative": vInconclusive})
	if len(r.Tests) == 1 {
		reason := r.Tests[0].Reason
		if !strings.Contains(reason, "replace the source of your --link web/node_modules") || strings.Contains(reason, "[=SRC]") {
			t.Errorf("reason %q does not ask to replace the link source", reason)
		}
	}
}

// The caller also has fx-dep in the root node_modules, which the run links
// explicitly: the hint must not tell the caller to pass that link again.
// Mutation: drop the linksNodeModules check in vitestEnvReason and the
// reason names "--link node_modules[=SRC]" too, so this fails by assertion.
func TestVitestHintSkipsExplicitLink(t *testing.T) {
	nm := nodeModules(t)
	f, _ := wsFixture(t, "", wsTest)
	root := filepath.Join(f.dir, "node_modules", "fx-dep")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte("{\"name\":\"fx-dep\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "INCONCLUSIVE", map[string]string{"abs of a negative": vInconclusive})
	if len(r.Tests) != 1 {
		t.Fatalf("want one test report, got %d", len(r.Tests))
	}
	reason := r.Tests[0].Reason
	if !strings.Contains(reason, "--link web/node_modules[=SRC]") {
		t.Errorf("reason %q lacks the web link", reason)
	}
	if strings.Contains(reason, "--link node_modules[=SRC]") {
		t.Errorf("reason %q repeats the explicit --link node_modules", reason)
	}
}

// tsFixture: wsFixture without the fx-dep import, plus a typescript package
// in the caller's checkout whose entry writes marker (an absolute path) when
// anything loads it, and exports createSourceFile.
func tsFixture(t *testing.T, marker string) *fixture {
	t.Helper()
	f, _ := wsFixture(t, "", strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1))
	writeTS(t, filepath.Join(f.dir, "node_modules"), "require('fs').writeFileSync("+strconv.Quote(marker)+", 'loaded')\nexports.createSourceFile = function () {}\n")
	return f
}

// writeTS creates nm/typescript with the given entry.
func writeTS(t *testing.T, nm, index string) {
	t.Helper()
	ts := filepath.Join(nm, "typescript")
	if err := os.MkdirAll(ts, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]string{"package.json": "{\"name\":\"typescript\",\"main\":\"index.js\"}\n", "index.js": index} {
		if err := os.WriteFile(filepath.Join(ts, name), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// typescript lives only in the caller's checkout: the clone has no
// node_modules, so the sandboxed tsparse cannot resolve it. That is an
// environment gap naming --link, not an ERROR; linking gives the verdict. The
// verdict comes from the clone-side run alone: the caller's typescript (whose
// entry writes a marker when loaded) is never loaded or run by oxred.
// Mutations: drop the errors.As branch after identify in core.go and this
// fails by assertion (ERROR); load the caller's typescript from tsGap and the
// marker check fails.
func TestVitestParseUnlinkedTypescriptInconclusive(t *testing.T) {
	nm := nodeModules(t)
	noTypescriptFallback(t)
	marker := filepath.Join(t.TempDir(), "caller-typescript-loaded")
	f := tsFixture(t, marker)
	r := f.run()
	if r.Verdict != "INCONCLUSIVE" || r.ExitCode != 19 {
		t.Fatalf("verdict %s exit %d (%s), want INCONCLUSIVE 19", r.Verdict, r.ExitCode, r.Reason)
	}
	for _, want := range []string{"typescript", "--link node_modules[=SRC]"} {
		if !strings.Contains(r.Reason, want) {
			t.Errorf("reason %q does not contain %q", r.Reason, want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("oxred loaded the caller's typescript (marker written): nothing in the caller's tree may run")
	}
	r = f.run("--link", "node_modules="+nm) // the hint works
	expect(t, r, "RED", map[string]string{"abs of a negative": vRed})
}

// The reason carries no derived path: with --js-root web and a hoisted
// install it names the workspace root, and an explicit --link whose source
// lacks typescript is called out.
// Mutation: derive the link name from --js-root again and the first check
// fails by assertion.
func TestVitestParseTypescriptReasonWording(t *testing.T) {
	noTypescriptFallback(t)
	f := tsFixture(t, filepath.Join(t.TempDir(), "m"))
	r := f.run("--js-root", "web")
	if r.Verdict != "INCONCLUSIVE" || !strings.Contains(r.Reason, "workspace root") || strings.Contains(r.Reason, "web/node_modules") {
		t.Fatalf("verdict %s reason %q, want INCONCLUSIVE naming the workspace root only", r.Verdict, r.Reason)
	}
	r = f.run("--link", "node_modules="+t.TempDir())
	if r.Verdict != "INCONCLUSIVE" || !strings.Contains(r.Reason, "lacks typescript") {
		t.Fatalf("verdict %s reason %q, want INCONCLUSIVE saying the link source lacks typescript", r.Verdict, r.Reason)
	}
}

// With --js-root web, a --link of a sibling workspace's node_modules is never
// seen by resolution from web, so the hint does not blame it: it falls back to
// the generic --link fix. A link of web/node_modules itself is the install
// resolution sees, and it is named.
// Mutation: drop the location check in tsGap (adapter_script.go) and the first
// case fails by assertion (the reason names the sibling link).
func TestVitestParseTypescriptHintIsLocationAware(t *testing.T) {
	noTypescriptFallback(t)
	f := tsFixture(t, filepath.Join(t.TempDir(), "m"))
	r := f.run("--js-root", "web", "--link", "other/node_modules="+t.TempDir())
	if r.Verdict != "INCONCLUSIVE" {
		t.Fatalf("verdict %s reason %q, want INCONCLUSIVE", r.Verdict, r.Reason)
	}
	for _, unwanted := range []string{"replace it", "other/node_modules"} {
		if strings.Contains(r.Reason, unwanted) {
			t.Errorf("reason %q contains %q: a sibling workspace's node_modules is not resolution's business", r.Reason, unwanted)
		}
	}
	if !strings.Contains(r.Reason, "--link node_modules[=SRC]") {
		t.Errorf("reason %q lacks the generic --link fix", r.Reason)
	}
	r = f.run("--js-root", "web", "--link", "web/node_modules="+t.TempDir())
	if r.Verdict != "INCONCLUSIVE" || !strings.Contains(r.Reason, "lacks typescript: replace it") {
		t.Fatalf("verdict %s reason %q, want INCONCLUSIVE naming the js root's own link", r.Verdict, r.Reason)
	}
}

// typescript resolves in the clone but throws on load: not a link gap, so an
// ERROR, never INCONCLUSIVE.
// Mutation: make tsparse exit with the unresolved status on a load failure
// and this fails by assertion.
func TestVitestParseTypescriptLoadFailureErrors(t *testing.T) {
	noTypescriptFallback(t)
	f, _ := wsFixture(t, "", strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1))
	bad := t.TempDir()
	writeTS(t, bad, "throw new Error('boom')\n")
	r := f.run("--link", "node_modules="+bad)
	if r.Verdict != "ERROR" || !strings.Contains(r.Error, "failed to load") {
		t.Fatalf("verdict %s error %q, want ERROR naming the load failure", r.Verdict, r.Error)
	}
}

// oldViteTsconfigNM returns a node_modules like real whose vitest entry first
// does what vite <= 8.4.3 did, then runs the real vitest: a tsconfig `extends`
// that does not resolve fails the run with "[TSCONFIG_ERROR] Failed to load
// tsconfig '<spec>': Tsconfig not found". vite >= 8.4.4 (rolldown 1.5) only
// warns and runs the test with default compiler options, so the real vitest
// can no longer force that failure; oxred still meets it from older vite, and
// the tsconfig fixtures guard its handling. Every other entry (and every file
// of the vitest package) is a symlink to the real one, so `import 'vitest'`
// resolves to the real package.
func oldViteTsconfigNM(t *testing.T, real string) string {
	t.Helper()
	nm := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(filepath.Join(nm, "vitest"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range mustReadDir(t, real) {
		if e != "vitest" {
			if err := os.Symlink(filepath.Join(real, e), filepath.Join(nm, e)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rv := filepath.Join(real, "vitest")
	for _, e := range mustReadDir(t, rv) {
		if e != "vitest.mjs" {
			if err := os.Symlink(filepath.Join(rv, e), filepath.Join(nm, "vitest", e)); err != nil {
				t.Fatal(err)
			}
		}
	}
	stub := `import fs from 'node:fs'
import path from 'node:path'
const out = process.argv.find((a) => a.startsWith('--outputFile=')).slice('--outputFile='.length)
const file = path.resolve(process.cwd(), process.argv[process.argv.length - 1])
const isFile = (p) => { try { return fs.statSync(p).isFile() } catch { return false } }
const find = (dir, name) => { for (let d = dir; ; d = path.dirname(d)) { if (isFile(path.join(d, name))) return path.join(d, name); if (d === path.dirname(d)) return '' } }
const tsconfig = find(path.dirname(file), 'tsconfig.json')
let missing = ''
if (tsconfig) {
  let ext = ''
  try { ext = JSON.parse(fs.readFileSync(tsconfig, 'utf8')).extends || '' } catch {}
  if (typeof ext === 'string' && ext) {
    const base = path.dirname(tsconfig)
    let found = false
    if (ext.startsWith('.') || path.isAbsolute(ext)) {
      const p = path.resolve(base, ext)
      found = isFile(p) || isFile(p + '.json')
    } else if (!/^[$~#]|^@\//.test(ext)) {
      for (let d = base; !found; d = path.dirname(d)) {
        const p = path.join(d, 'node_modules', ext)
        found = isFile(p) || isFile(p + '.json') || isFile(path.join(p, 'tsconfig.json'))
        if (d === path.dirname(d)) break
      }
    }
    if (!found) missing = ext
  }
}
if (missing) {
  const message = "Error: Transform failed with 1 error:\n\n[TSCONFIG_ERROR] Failed to load tsconfig '" + missing + "': Tsconfig not found\n\n  Plugin: vite:oxc\n  File: " + file
  fs.writeFileSync(out, JSON.stringify({ testResults: [{ name: file, status: 'failed', message, assertionResults: [] }] }))
  process.exit(1)
}
await import('./real.mjs')
`
	// the sandbox reads through symlinks inside the link, not absolute paths outside it
	if err := os.Symlink(filepath.Join(rv, "vitest.mjs"), filepath.Join(nm, "vitest", "real.mjs")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nm, "vitest", "vitest.mjs"), []byte(stub), 0o644); err != nil {
		t.Fatal(err)
	}
	return nm
}

func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// On a vite that tolerates a broken tsconfig (>= 8.4.4) the revert run
// reaches the test, so the verdict is the test's own: RED, with no
// environment reason and no link hint (nothing failed that a link could fix).
// Runs against the real vitest of the selftest pin.
func TestVitestToleratedTsconfigIsRed(t *testing.T) {
	nm := nodeModules(t)
	test := strings.Replace(wsTest, "import { one } from 'fx-dep'\n", "const one = 1\n", 1)
	f, _ := wsFixture(t, "{\"extends\":\"$app/tsconfig\"}\n", test)
	r := f.run("--link", "node_modules="+nm)
	expect(t, r, "RED", map[string]string{"abs of a negative": vRed})
	if len(r.Tests) == 1 && strings.Contains(r.Tests[0].Reason, "--link") {
		t.Errorf("reason %q hints at a link although nothing failed", r.Tests[0].Reason)
	}
}
