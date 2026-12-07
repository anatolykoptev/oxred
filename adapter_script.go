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
