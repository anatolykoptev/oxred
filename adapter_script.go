// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//go:embed scripts/tsparse.cjs scripts/pyparse.py
var scriptFS embed.FS

// scriptOut is what scripts/tsparse.cjs and scripts/pyparse.py print. Every
// position is a UTF-8 byte offset into the exact bytes the script was given
// (end exclusive); no script prints a row. The rows are computed here, by
// source.
type scriptOut struct {
	Tests []struct {
		Name  string   `json:"name"`
		Start int      `json:"start"`
		End   int      `json:"end"`
		Refs  []string `json:"refs"`
	} `json:"tests"`
	// Helpers is each non-test top-level declaration's extent.
	Helpers map[string][2]int `json:"helpers"`
	// Comments is the byte range of every comment; null when the script could
	// not place them.
	Comments *[][2]int `json:"comments"`
	// Literals is the byte range of every string, regular expression and
	// template literal part; null when the script could not place them. Only
	// the TypeScript parser reports it.
	Literals *[][2]int `json:"literals"`
}

// tsExitUnresolvable is the exit status oxred asks scripts/tsparse.cjs to use
// when `typescript` does not resolve from the js root of the clone (defined
// here once and passed as an argument; the stderr text is free).
const tsExitUnresolvable = 4

// tsExitNoCompilerAPI is the exit status oxred asks scripts/tsparse.cjs to use
// when the clone's typescript resolves but lacks the JS compiler API (defined
// here once and passed as an argument; the stderr text is free). The pinned
// fallback can repair that, unlike the other parser failures (a load failure,
// invalid UTF-8), which keep the generic exit 3.
const tsExitNoCompilerAPI = 5

// tsNeedsFallback: the parser's status says the clone's own typescript could
// not parse the file, and the pinned install is what it asked for.
func tsNeedsFallback(pr procResult) bool {
	return pr.Exit == tsExitUnresolvable || pr.Exit == tsExitNoCompilerAPI
}

// provisionTypeScriptFallback installs the pinned fallback on first need and
// lets the sandbox read it. The install runs outside the sandbox, once per
// run: a clone whose typescript works never reaches it.
func (rc *runCtx) provisionTypeScriptFallback(ctx context.Context) string {
	if rc.tsFallback != "" {
		return rc.tsFallback
	}
	if rc.tsFallbackTried {
		return ""
	}
	rc.tsFallbackTried = true
	dir := typescriptFallback(ctx)
	if dir == "" {
		return ""
	}
	if rc.iso != nil {
		if err := rc.iso.allowRead(dir); err != nil {
			return ""
		}
	}
	rc.tsFallback = dir
	return dir
}

// envGapError: the run cannot judge because the clone has no typescript (an
// unlinked node_modules). It ends the run as INCONCLUSIVE with the reason,
// like a vitest collection error does. It is decided from the sandboxed
// parse inside the clone alone: nothing in the caller's tree is read or run.
type envGapError struct {
	reason string     // the report's text: names the path or package and the --link to pass
	brief  reasonText // the history's fixed text
}

func (e *envGapError) Error() string { return e.reason }

// tsGap is the reason for a tsparse "typescript not resolvable" status.
func (rc *runCtx) tsGap(path string) error {
	fix := "pass --link node_modules[=SRC] naming an install that has typescript (the workspace root when it is hoisted)"
	jr := filepath.Clean(rc.opt.jsRoot)
	for _, l := range rc.opt.links {
		name, _, _ := strings.Cut(l, "=")
		dir := filepath.Clean(name)
		if filepath.Base(dir) != "node_modules" {
			continue
		}
		// Node resolves from the js root upward, so a linked node_modules is
		// the install to fix only when it sits at the js root or one of its
		// ancestors up to the clone root; a sibling workspace's is never seen
		// from there and the generic fix applies.
		if rel, err := filepath.Rel(filepath.Dir(dir), jr); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		fix = "the source of your --link " + name + " lacks typescript: replace it with an install that has it (the workspace root when it is hoisted)"
		break
	}
	return &envGapError{reason: fmt.Sprintf("cannot parse %s: typescript is not resolvable in the clone (an environment failure, not a test failure): %s", path, fix), brief: briefTypescript}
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
	ts := script == "scripts/tsparse.cjs"
	run := func(fallback string) (procResult, error) {
		args := append([]string{}, args...)
		if ts {
			args = append(args, rc.jsRoot(), tmp, strconv.Itoa(tsExitUnresolvable), strconv.Itoa(tsExitNoCompilerAPI), fallback)
		} else {
			args = append(args, tmp)
		}
		return rc.exec(ctx, rc.out, interp, args...)
	}
	fallback := ""
	if ts {
		fallback = rc.tsFallback
	}
	pr, err := run(fallback)
	if err != nil {
		return parsed{}, err
	}
	// The clone's own typescript is tried first. Only its own status for
	// "cannot parse this" provisions the pinned install, and only once.
	if ts && fallback == "" && tsNeedsFallback(pr) {
		if fb := rc.provisionTypeScriptFallback(ctx); fb != "" {
			if pr, err = run(fb); err != nil {
				return parsed{}, err
			}
		}
	}
	if pr.Exit != 0 {
		if ts && pr.Exit == tsExitUnresolvable {
			return parsed{}, rc.tsGap(path)
		}
		return parsed{}, fmt.Errorf("parse %s: %s", path, tail(string(pr.Stderr), 10))
	}
	var so scriptOut
	if err := json.Unmarshal(pr.Stdout, &so); err != nil {
		return parsed{}, fmt.Errorf("parse %s: %v", path, err)
	}
	return so.parsed(path, src, script)
}

// parsed turns a script's offsets into a parse of src. An extent outside the
// file is an error, never a guess; ranges the file does not confirm leave Code
// empty (source.mask), so the caller reads the raw diff lines.
func (so scriptOut) parsed(path string, blob []byte, script string) (parsed, error) {
	src := newSource(blob)
	p := parsed{Helpers: map[string]string{}, RowStart: src.f.Lines()}
	opens := opensHashComment
	if script == "scripts/tsparse.cjs" {
		opens = opensTSMasked
	}
	// TypeScript masks comments and literal text together: an assertion-shaped
	// word inside either is not code. Both lists are needed, so a script that
	// could place only one leaves Code empty and the caller reads raw rows.
	if so.Comments != nil && (script != "scripts/tsparse.cjs" || so.Literals != nil) {
		ranges := append([][2]int{}, (*so.Comments)...)
		if so.Literals != nil {
			ranges = append(ranges, (*so.Literals)...)
		}
		if rows, ok := src.mask(ranges, opens); ok {
			p.Code = rows
		}
	}
	for _, t := range so.Tests {
		if !src.inside(t.Start, t.End) {
			return parsed{}, fmt.Errorf("parse %s: test %q lies outside the file (%d..%d of %d bytes)", path, t.Name, t.Start, t.End, len(blob))
		}
		start, end := src.extent(t.Start, t.End)
		p.Tests = append(p.Tests, testDecl{Name: t.Name, Start: start, End: end, Body: src.text(t.Start, t.End), Refs: t.Refs})
	}
	names := make([]string, 0, len(so.Helpers))
	for n := range so.Helpers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		e := so.Helpers[n]
		if !src.inside(e[0], e[1]) {
			return parsed{}, fmt.Errorf("parse %s: helper %q lies outside the file (%d..%d of %d bytes)", path, n, e[0], e[1], len(blob))
		}
		txt := src.text(e[0], e[1])
		p.Helpers[n] = hashText(txt)
		if !testLikeDef.MatchString(txt) {
			start, end := src.extent(e[0], e[1])
			p.Spans = append(p.Spans, declSpan{n, start, end, e[0], e[1]})
		}
	}
	return p, nil
}

// testLikeDef: a helper (a class, a describe-less block) that itself holds
// test definitions is not a helper extent for the diff-side check.
var testLikeDef = regexp.MustCompile(`(?m)^\s*(?:async\s+)?def\s+test\w*\s*\(|\b(?:it|test)(?:\.each\([^)]*\))?\s*\(`)
