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
	"strconv"
	"strings"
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
	// Spans is each helper's 1-based line extent, in the file's own line
	// numbering (git's): read from the parser, never found by searching the
	// text, which a CRLF file would defeat.
	Spans map[string][2]int `json:"spans"`
	// Code is the file with its comments blanked (parsed.Code); null when the
	// script could not place them.
	Code *string `json:"code"`
}

// tsExitUnresolvable is the exit status oxred asks scripts/tsparse.cjs to use
// when `typescript` does not resolve from the js root of the clone (defined
// here once and passed as an argument; the stderr text is free).
const tsExitUnresolvable = 4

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
	for _, l := range rc.opt.links {
		name, _, _ := strings.Cut(l, "=")
		if filepath.Base(filepath.Clean(name)) == "node_modules" {
			fix = "the source of your --link " + name + " lacks typescript: replace it with an install that has it (the workspace root when it is hoisted)"
			break
		}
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
	if script == "scripts/tsparse.cjs" {
		args = append(args, rc.jsRoot(), tmp, strconv.Itoa(tsExitUnresolvable))
	} else {
		args = append(args, tmp)
	}
	pr, err := rc.exec(ctx, rc.out, interp, args...)
	if err != nil {
		return parsed{}, err
	}
	if pr.Exit != 0 {
		if script == "scripts/tsparse.cjs" && pr.Exit == tsExitUnresolvable {
			return parsed{}, rc.tsGap(path)
		}
		return parsed{}, fmt.Errorf("parse %s: %s", path, tail(string(pr.Stderr), 10))
	}
	var so scriptOut
	if err := json.Unmarshal(pr.Stdout, &so); err != nil {
		return parsed{}, fmt.Errorf("parse %s: %v", path, err)
	}
	p := parsed{Helpers: map[string]string{}}
	if so.Code != nil {
		p.Code = strings.Split(*so.Code, "\n")
	}
	for _, t := range so.Tests {
		p.Tests = append(p.Tests, testDecl{Name: t.Name, Start: t.Start, End: t.End, Body: t.Body, Refs: t.Refs})
	}
	for n, txt := range so.Helpers {
		p.Helpers[n] = hashText(txt)
		if sp, ok := so.Spans[n]; ok && txt != "" && !testLikeDef.MatchString(txt) {
			p.Spans = append(p.Spans, sp)
		}
	}
	return p, nil
}

// testLikeDef: a helper (a class, a describe-less block) that itself holds
// test definitions is not a helper extent for the diff-side check.
var testLikeDef = regexp.MustCompile(`(?m)^\s*(?:async\s+)?def\s+test\w*\s*\(|\b(?:it|test)(?:\.each\([^)]*\))?\s*\(`)
