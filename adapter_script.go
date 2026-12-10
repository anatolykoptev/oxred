// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

//go:embed scripts/tsparse.cjs scripts/pyparse.py
var scriptFS embed.FS

type scriptOut struct {
	Tests []struct {
		Name  string   `json:"name"`
		Start int      `json:"start"`
		End   int      `json:"end"`
		Body  string   `json:"body"`
		Refs  []string `json:"refs"`
	} `json:"tests"`
	Helpers map[string]string `json:"helpers"`
}

// tsExitUnresolvable is scripts/tsparse.cjs's exit status when `typescript`
// does not resolve from the js root of the clone (its stderr text is free).
const tsExitUnresolvable = 4

// tsProbe loads typescript from the directory in argv[1] exactly as tsparse
// does and exits 0 only when its JS compiler API is usable.
const tsProbe = `try { const t = require(require.resolve('typescript', { paths: [process.argv[1]] })); process.exit(typeof t.createSourceFile === 'function' ? 0 : 1) } catch (e) { process.exit(1) }`

// envGapError: the run cannot judge because the clone lacks a dependency the
// caller's checkout has (an unlinked node_modules). It ends the run as
// INCONCLUSIVE with the reason, like a vitest collection error does.
type envGapError struct{ reason string }

func (e *envGapError) Error() string { return e.reason }

// callerTypescriptDir returns the repo-relative directory (js root up to the
// repo root) from which the caller's checkout resolves AND loads a usable
// typescript, "" when none does. A manifest alone, or a package that fails to
// load, does not count: it is the caller's own broken install, not a link gap.
func (rc *runCtx) callerTypescriptDir(ctx context.Context) string {
	for d := filepath.Join(rc.repo, rc.opt.jsRoot); ; d = filepath.Dir(d) {
		if dirExists(filepath.Join(d, "node_modules", "typescript")) {
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			cmd := exec.CommandContext(pctx, "node", "-e", tsProbe, d)
			cmd.Dir = d
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			err := cmd.Run()
			cancel()
			if err == nil {
				rel, _ := filepath.Rel(rc.repo, d)
				return filepath.ToSlash(rel)
			}
		}
		if d == rc.repo || d == filepath.Dir(d) {
			return ""
		}
	}
}

// tsGap classifies a tsparse "typescript not resolvable" failure. When the
// caller's checkout resolves and loads typescript and the clone does not,
// that is an environment gap naming the --link of the directory that holds it
// (or the link source to replace). When the caller lacks it too, linking
// cannot help: a plain error that says to install it first.
func (rc *runCtx) tsGap(ctx context.Context, path string, stderr []byte) error {
	d := rc.callerTypescriptDir(ctx)
	if d == "" {
		return fmt.Errorf("parse %s: %s; install typescript (<= 6) in the checkout, then pass --link %s", path, strings.TrimSpace(tail(string(stderr), 10)), nodeModulesName(filepath.ToSlash(filepath.Clean(rc.opt.jsRoot))))
	}
	name := nodeModulesName(d)
	fix := "pass --link " + name + "[=SRC]"
	if rc.linksNodeModules(d) {
		fix = "replace the source of your --link " + name + " (it lacks typescript)"
	}
	return &envGapError{reason: fmt.Sprintf("cannot parse %s: typescript resolves in the caller's checkout but not in the clone (an environment failure, not a test failure): %s", path, fix)}
}

// parseWithScript writes src to a temp file and runs an embedded parser.
func parseWithScript(ctx context.Context, rc *runCtx, script, interp string, argsBefore []string, path string, src []byte) (parsed, error) {
	sp := filepath.Join(rc.out, filepath.Base(script))
	if _, err := os.Stat(sp); err != nil {
		b, _ := scriptFS.ReadFile(script)
		if err := os.WriteFile(sp, b, 0o644); err != nil {
			return parsed{}, err
		}
	}
	tmp := filepath.Join(rc.out, "parse-input"+filepath.Ext(path))
	if err := os.WriteFile(tmp, src, 0o644); err != nil {
		return parsed{}, err
	}
	args := append(append([]string{}, argsBefore...), sp)
	if script == "scripts/tsparse.cjs" {
		args = append(args, rc.jsRoot(), tmp)
	} else {
		args = append(args, tmp)
	}
	pr, err := rc.exec(ctx, rc.out, interp, args...)
	if err != nil {
		return parsed{}, err
	}
	if pr.Exit != 0 {
		if script == "scripts/tsparse.cjs" && pr.Exit == tsExitUnresolvable {
			return parsed{}, rc.tsGap(ctx, path, pr.Stderr)
		}
		return parsed{}, fmt.Errorf("parse %s: %s", path, tail(string(pr.Stderr), 10))
	}
	var so scriptOut
	if err := json.Unmarshal(pr.Stdout, &so); err != nil {
		return parsed{}, fmt.Errorf("parse %s: %v", path, err)
	}
	p := parsed{Helpers: map[string]string{}}
	for _, t := range so.Tests {
		p.Tests = append(p.Tests, testDecl{Name: t.Name, Start: t.Start, End: t.End, Body: t.Body, Refs: t.Refs})
	}
	for n, txt := range so.Helpers {
		p.Helpers[n] = hashText(txt)
		if i := strings.Index(string(src), txt); i >= 0 && txt != "" && !testLikeDef.MatchString(txt) {
			start := strings.Count(string(src[:i]), "\n") + 1
			p.Spans = append(p.Spans, [2]int{start, start + strings.Count(txt, "\n")})
		}
	}
	return p, nil
}

// testLikeDef: a helper (a class, a describe-less block) that itself holds
// test definitions is not a helper extent for the diff-side check.
var testLikeDef = regexp.MustCompile(`(?m)^\s*(?:async\s+)?def\s+test\w*\s*\(|\b(?:it|test)(?:\.each\([^)]*\))?\s*\(`)
