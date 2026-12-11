// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
