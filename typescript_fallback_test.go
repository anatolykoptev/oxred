// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// noTypescriptFallback makes a scenario take the no-fallback path: the pinned
// install under ./selftest.sh must not hide what happens without it.
func noTypescriptFallback(t *testing.T) {
	t.Helper()
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })
	typescriptFallback = func(context.Context) string { return "" }
}

// typescript7Stub makes files hold a resolvable TypeScript 7 (native) package:
// a version, and no createSourceFile JS compiler API.
func typescript7Stub(files map[string]string) {
	files["node_modules/typescript/package.json"] = "{\"name\":\"typescript\",\"version\":\"7.0.0\",\"main\":\"index.js\"}\n"
	files["node_modules/typescript/index.js"] = "module.exports = { version: '7.0.0' }\n"
}

// A repo on TypeScript 7 can still be parsed with the pinned fallback: the
// spec's tests are listed. Without a fallback the parse keeps today's unusable
// status (exit 3, no JS compiler API), which oxred reports as ERROR. The
// fallback is the TypeScript 6 ./selftest.sh already cached (no network here).
// Mutation: stop trying the fallback when the repo's typescript has no
// createSourceFile and the first half fails by assertion (no test listed);
// accept the fallback without createSourceFile and the second half fails.
func TestVitestTypeScript7Fallback(t *testing.T) {
	nm := nodeModules(t)
	base := map[string]string{
		"package.json": "{\"type\":\"module\"}\n",
		"src/m.ts":     "export function abs(x: number): number {\n  return x\n}\n",
	}
	typescript7Stub(base)
	f := newFixture(t, base, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
	})
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })

	typescriptFallback = func(context.Context) string { return filepath.Dir(nm) }
	r := f.run()
	if len(r.Tests) != 1 || r.Tests[0].Name != "abs of a negative" {
		t.Fatalf("with the fallback: listed %+v (verdict %s, error %s), want the spec's test", r.Tests, r.Verdict, r.Error)
	}
	if r.Verdict == "ERROR" {
		t.Errorf("with the fallback: verdict ERROR (%s), want the parse to succeed", r.Error)
	}

	typescriptFallback = func(context.Context) string { return "" }
	r = f.run()
	if r.Verdict != "ERROR" || r.ExitCode != 3 {
		t.Fatalf("without the fallback: verdict %s exit %d (%s), want ERROR 3", r.Verdict, r.ExitCode, r.Error)
	}
	if !strings.Contains(r.Error, "no JS compiler API") {
		t.Errorf("without the fallback: error %q does not keep today's unusable message", r.Error)
	}
}

// A clone whose own TypeScript parses the spec must never provision the
// pinned install, on any run: the parser's success is what decides.
// Mutation: call typescriptFallback at setup again (before the parse) and the
// provider count is 1, not 0.
func TestVitestWorkingTypeScriptNeverProvisionsFallback(t *testing.T) {
	nm := nodeModules(t)
	calls := 0
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })
	typescriptFallback = func(context.Context) string {
		calls++
		return ""
	}
	f := newFixture(t, map[string]string{
		"package.json": "{\"type\":\"module\"}\n", ".gitignore": "node_modules\n",
		"src/m.ts": "export function abs(x: number): number {\n  return x\n}\n",
	}, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
	})
	expect(t, f.run("--link", "node_modules="+nm), "RED", map[string]string{"abs of a negative": vRed})
	if calls != 0 {
		t.Errorf("the fallback provider ran %d time(s) though the clone's typescript works", calls)
	}
}

// A repo typescript that THROWS on load with a message carrying the
// "has no JS compiler API" phrase is a load failure (exit 3), not a missing-API
// one: the decision is by status, so the pinned install is not provisioned and
// the provider runs 0 times. The parse stays the load failure (ERROR).
// Mutation: restore the stderr-text match in tsNeedsFallback and the provider
// runs once for this run, failing the count by assertion.
func TestVitestTypeScriptLoadFailureWithPhraseNeverProvisionsFallback(t *testing.T) {
	calls := 0
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })
	typescriptFallback = func(context.Context) string {
		calls++
		return ""
	}
	base := map[string]string{
		"package.json": "{\"type\":\"module\"}\n",
		"src/m.ts":     "export function abs(x: number): number {\n  return x\n}\n",
		// A typescript package whose entry throws on load with the phrase: a load
		// failure (exit 3), not a resolvable package missing the API.
		"node_modules/typescript/package.json": "{\"name\":\"typescript\",\"version\":\"7.0.0\",\"main\":\"index.js\"}\n",
		"node_modules/typescript/index.js":     "throw new Error('has no JS compiler API')\n",
	}
	f := newFixture(t, base, map[string]string{
		"src/m.ts":      "export function abs(x: number): number {\n  return x < 0 ? -x : x\n}\n",
		"src/m.test.ts": "import { expect, it } from 'vitest'\nimport { abs } from './m'\n\nit('abs of a negative', () => {\n  expect(abs(-2)).toBe(2)\n})\n",
	})
	r := f.run()
	if calls != 0 {
		t.Errorf("the fallback provider ran %d time(s) for a load failure whose message carries the phrase", calls)
	}
	if r.Verdict != "ERROR" || !strings.Contains(r.Error, "failed to load") {
		t.Errorf("verdict %s error %q, want ERROR naming the load failure", r.Verdict, r.Error)
	}
}

// A repo with no TypeScript at all is parsed with the populated fallback, so
// the parse is not the missing-typescript INCONCLUSIVE.
// Mutation: try the fallback only when rc.tsFallback was set at setup and this
// fails by assertion (parse reports typescript not resolvable).
func TestVitestParseUsesFallbackWithoutRepoTypeScript(t *testing.T) {
	nm := nodeModules(t)
	calls := 0
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })
	typescriptFallback = func(context.Context) string {
		calls++
		return filepath.Dir(nm)
	}
	rc := &runCtx{
		opt: &options{timeout: time.Minute},
		wt:  t.TempDir(),
		out: t.TempDir(),
		iso: &isolation{},
	}
	src := []byte("import { expect, it } from 'vitest'\n\nit('runs', () => {\n  expect(1).toBe(1)\n})\n")
	for i := 0; i < 2; i++ {
		p, err := (vitestAdapter{}).parse(context.Background(), rc, "src/m.test.ts", src)
		if err != nil {
			t.Fatalf("parse %d without a repo typescript: %v", i+1, err)
		}
		if len(p.Tests) != 1 || p.Tests[0].Name != "runs" {
			t.Fatalf("parse %d listed %+v, want the spec's test", i+1, p.Tests)
		}
	}
	if calls != 1 {
		t.Errorf("fallback provider ran %d time(s), want once for the run", calls)
	}
}

// A failed provisioning attempt is tried once for the run, not once per spec:
// the install can be slow even when it fails.
// Mutation: drop the tried guard and the provider runs twice.
func TestVitestFallbackFailureTriedOnce(t *testing.T) {
	calls := 0
	orig := typescriptFallback
	t.Cleanup(func() { typescriptFallback = orig })
	typescriptFallback = func(context.Context) string {
		calls++
		return ""
	}
	rc := &runCtx{
		opt: &options{timeout: time.Minute},
		wt:  t.TempDir(),
		out: t.TempDir(),
		iso: &isolation{},
	}
	src := []byte("import { it } from 'vitest'\n\nit('runs', () => {})\n")
	for i := 0; i < 2; i++ {
		if _, err := (vitestAdapter{}).parse(context.Background(), rc, "src/m.test.ts", src); err == nil {
			t.Fatalf("parse %d without a repo typescript or fallback: no environment error", i+1)
		}
	}
	if calls != 1 {
		t.Errorf("fallback provider ran %d time(s), want once for the run", calls)
	}
}

// tempTypeScriptCache points os.UserCacheDir at a fresh dir and returns the
// pinned fallback path under it.
func tempTypeScriptCache(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "oxred", "typescript-"+typescriptFallbackVersion)
}

// npmStub puts a shell script named npm first on PATH.
func npmStub(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// npmPublishes is the stub body: write a usable pinned install under --prefix.
const npmPublishes = `
prefix=
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) shift; prefix=$1 ;;
  esac
  shift
done
[ -n "$prefix" ] || exit 2
mkdir -p "$prefix/node_modules/typescript/lib"
printf 'exports.createSourceFile = function () {}\n' > "$prefix/node_modules/typescript/lib/typescript.js"
printf '{"name":"typescript","version":"` + typescriptFallbackVersion + `"}\n' > "$prefix/node_modules/typescript/package.json"
`

// noTypeScriptInstallTemps: a failed or completed install leaves no temp
// sibling behind.
func noTypeScriptInstallTemps(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	prefix := "." + filepath.Base(dir) + "-"
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			t.Errorf("the install left its temp dir %s", e.Name())
		}
	}
}

// The production provider installs into a temp sibling and publishes only a
// complete tree: success renames it into place, failure and an incomplete
// install leave no cache dir. The stub npm is on PATH, so this exercises
// cacheTypescriptFallback itself, not a test substitute.
// Mutations: install into the final dir and the failure/incomplete halves
// fail by assertion (a dir remains); judge readiness by package.json and the
// incomplete half publishes.
func TestCacheTypescriptFallbackAtomic(t *testing.T) {
	t.Run("success publishes the install", func(t *testing.T) {
		want := tempTypeScriptCache(t)
		npmStub(t, npmPublishes)
		if got := cacheTypescriptFallback(context.Background()); got != want {
			t.Fatalf("fallback = %q, want %q", got, want)
		}
		if !fileExists(filepath.Join(want, "node_modules", "typescript", "lib", "typescript.js")) {
			t.Errorf("published dir has no node_modules/typescript/lib/typescript.js")
		}
		noTypeScriptInstallTemps(t, want)
	})

	t.Run("failed install leaves no dir", func(t *testing.T) {
		want := tempTypeScriptCache(t)
		npmStub(t, "exit 7\n")
		if got := cacheTypescriptFallback(context.Background()); got != "" {
			t.Fatalf("fallback = %q, want none after a failed install", got)
		}
		if fileExists(want) {
			t.Errorf("a failed install left the cache dir %s", want)
		}
		noTypeScriptInstallTemps(t, want)
	})

	t.Run("incomplete install is not published", func(t *testing.T) {
		want := tempTypeScriptCache(t)
		npmStub(t, `
prefix=
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) shift; prefix=$1 ;;
  esac
  shift
done
mkdir -p "$prefix/node_modules/typescript"
printf '{"name":"typescript","version":"`+typescriptFallbackVersion+`"}\n' > "$prefix/node_modules/typescript/package.json"
`)
		if got := cacheTypescriptFallback(context.Background()); got != "" {
			t.Fatalf("fallback = %q, want none for a tree without lib/typescript.js", got)
		}
		if fileExists(want) {
			t.Errorf("an incomplete install was published as %s", want)
		}
		noTypeScriptInstallTemps(t, want)
	})

	t.Run("a stale broken cache dir is replaced", func(t *testing.T) {
		want := tempTypeScriptCache(t)
		if err := os.MkdirAll(filepath.Join(want, "node_modules", "typescript"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(want, "node_modules", "typescript", "package.json"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		npmStub(t, npmPublishes)
		if got := cacheTypescriptFallback(context.Background()); got != want {
			t.Fatalf("fallback = %q, want %q", got, want)
		}
		if !fileExists(filepath.Join(want, "node_modules", "typescript", "lib", "typescript.js")) {
			t.Errorf("the stale tree was not replaced by a complete install")
		}
		noTypeScriptInstallTemps(t, want)
	})
}

// selftest.sh pins the TypeScript it caches; the production fallback must pin
// the same version.
func TestSelftestTypescriptVersionMatchesFallback(t *testing.T) {
	b, err := os.ReadFile("selftest.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^TYPESCRIPT_VERSION=([0-9][0-9.]*)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("selftest.sh has no TYPESCRIPT_VERSION line")
	}
	if got := string(m[1]); got != typescriptFallbackVersion {
		t.Errorf("selftest.sh TYPESCRIPT_VERSION = %s, pinned fallback is %s", got, typescriptFallbackVersion)
	}
}
