// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/imports"
)

// ---- Go: declaration-level revert -------------------------------------------

type goDecl struct {
	key, kind          string // kind: func, const, var, type
	start, end         int    // byte offsets of the decl/spec (funcs include the doc comment)
	bodyStart, bodyEnd int
	text, bodyText     string
	names              []string
	fn                 *ast.FuncDecl
}

func goDeclKey(d *ast.FuncDecl) string {
	recv := ""
	if d.Recv != nil && len(d.Recv.List) > 0 {
		t := d.Recv.List[0].Type
		if s, ok := t.(*ast.StarExpr); ok {
			t = s.X
		}
		switch x := t.(type) {
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		}
		if id, ok := t.(*ast.Ident); ok {
			recv = id.Name + "."
		}
	}
	return "func " + recv + d.Name.Name
}

func goDecls(src []byte) (*token.FileSet, *ast.File, []goDecl, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
	if err != nil {
		return nil, nil, nil, err
	}
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	var out []goDecl
	inits := 0
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			g := goDecl{key: goDeclKey(d), kind: "func", start: off(d.Pos()), end: off(d.End()), names: []string{d.Name.Name}, fn: d}
			if d.Name.Name == "init" && d.Recv == nil {
				inits++
				g.key += "#" + strconv.Itoa(inits)
			}
			if d.Doc != nil {
				g.start = off(d.Doc.Pos())
			}
			if d.Body != nil {
				g.bodyStart, g.bodyEnd = off(d.Body.Pos()), off(d.Body.End())
				g.bodyText = string(src[g.bodyStart:g.bodyEnd])
			}
			g.text = string(src[g.start:g.end])
			out = append(out, g)
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				ns := specNames(s)
				g := goDecl{kind: d.Tok.String(), names: ns, key: d.Tok.String() + " " + strings.Join(ns, ","),
					start: off(s.Pos()), end: off(s.End())}
				if !d.Lparen.IsValid() { // ungrouped: take the whole decl incl. keyword
					g.start, g.end = off(d.Pos()), off(d.End())
				}
				g.text = string(src[g.start:g.end])
				out = append(out, g)
			}
		}
	}
	return fset, f, out, nil
}

// goChangedUnits lists decls changed between base and head (present in
// both), new decls (head only) and removed decls (base only).
func goChangedUnits(baseSrc, headSrc []byte) (changed, added, removed []goDecl, err error) {
	_, _, bd, err := goDecls(baseSrc)
	if err != nil {
		return nil, nil, nil, err
	}
	_, _, hd, err := goDecls(headSrc)
	if err != nil {
		return nil, nil, nil, err
	}
	bm := map[string]goDecl{}
	for _, d := range bd {
		bm[d.key] = d
	}
	hm := map[string]bool{}
	for _, d := range hd {
		hm[d.key] = true
		b, ok := bm[d.key]
		switch {
		case !ok:
			added = append(added, d)
		case hashText(b.text) != hashText(d.text):
			changed = append(changed, d)
		}
	}
	for _, d := range bd {
		if !hm[d.key] {
			removed = append(removed, d)
		}
	}
	return changed, added, removed, nil
}

type goRevertSpec struct {
	revert   map[string]bool // keys of changed decls to put back to base
	stub     map[string]bool // keys of new funcs to stub (zero results)
	readd    bool            // re-add base-only decls whose names are free in the package
	pkgNames map[string]bool // top-level names defined in other head files of the package
}

// goRevert rewrites headSrc per spec, then fixes imports (base imports added,
// unused ones dropped by x/tools/imports). filename must be the real path in
// the worktree so imports can resolve module packages.
func goRevert(filename string, baseSrc, headSrc []byte, spec goRevertSpec) ([]byte, []string, error) {
	var bd []goDecl
	if len(baseSrc) > 0 {
		var err error
		if _, _, bd, err = goDecls(baseSrc); err != nil {
			return nil, nil, err
		}
	}
	_, _, hd, err := goDecls(headSrc)
	if err != nil {
		return nil, nil, err
	}
	bm := map[string]goDecl{}
	for _, d := range bd {
		bm[d.key] = d
	}
	type edit struct {
		s, e int
		t    string
	}
	var edits []edit
	var applied []string
	hm := map[string]bool{}
	for _, d := range hd {
		hm[d.key] = true
		b, inBase := bm[d.key]
		switch {
		case inBase && spec.revert[d.key]:
			if d.kind == "func" && d.fn.Body != nil && b.fn.Body != nil && hashText(d.bodyText) != hashText(b.bodyText) {
				edits = append(edits, edit{d.bodyStart, d.bodyEnd, b.bodyText})
				applied = append(applied, "revert body of "+d.key)
			} else {
				edits = append(edits, edit{d.start, d.end, b.text})
				applied = append(applied, "revert "+d.key)
			}
		case !inBase && spec.stub[d.key] && d.kind == "func" && d.fn.Body != nil:
			edits = append(edits, edit{d.bodyStart, d.bodyEnd, goStubBody(headSrc, d.fn)})
			applied = append(applied, "stub "+d.key)
		}
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].s > edits[j].s })
	out := append([]byte{}, headSrc...)
	for _, e := range edits {
		out = append(append(append([]byte{}, out[:e.s]...), e.t...), out[e.e:]...)
	}
	if spec.readd {
		for _, d := range bd {
			if hm[d.key] {
				continue
			}
			free := true
			for _, n := range d.names {
				if spec.pkgNames[n] {
					free = false
				}
			}
			if free {
				txt := d.text
				if d.kind != "func" && !strings.HasPrefix(txt, d.kind) {
					txt = d.kind + " " + txt
				}
				out = append(out, []byte("\n"+txt+"\n")...)
				applied = append(applied, "re-add "+d.key)
			}
		}
	}
	if len(applied) == 0 {
		return headSrc, nil, nil
	}
	fixed, err := fixGoImports(filename, baseSrc, out)
	if err != nil {
		return nil, applied, err
	}
	return fixed, applied, nil
}

// goZeroResults is the zero-value expression text ("*new(T)") of every result
// type of ft, in order. ok is false when a result is named: a named result
// has no single zero expression to return.
func goZeroResults(src []byte, ft *ast.FuncType) ([]string, bool) {
	if ft.Results == nil || len(ft.Results.List) == 0 {
		return nil, true
	}
	var zs []string
	for _, f := range ft.Results.List {
		if len(f.Names) > 0 {
			return nil, false
		}
		zs = append(zs, "*new("+string(src[f.Type.Pos()-1:f.Type.End()-1])+")")
	}
	return zs, true
}

func goStubBody(src []byte, d *ast.FuncDecl) string {
	zs, ok := goZeroResults(src, d.Type)
	switch {
	case !ok:
		return "{ return }"
	case len(zs) == 0:
		return "{}"
	}
	return "{ return " + strings.Join(zs, ", ") + " }"
}

func fixGoImports(filename string, baseSrc, src []byte) ([]byte, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("reverted source does not parse: %w", err)
	}
	bf, err := parser.ParseFile(token.NewFileSet(), filename, baseSrc, parser.ImportsOnly)
	if err == nil {
		for _, is := range bf.Imports {
			p, _ := strconv.Unquote(is.Path.Value)
			name := ""
			if is.Name != nil {
				name = is.Name.Name
			}
			astutil.AddNamedImport(fset, f, name, p)
		}
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, f); err != nil {
		return nil, err
	}
	return imports.Process(filename, buf.Bytes(), &imports.Options{Comments: true, TabIndent: true, TabWidth: 8})
}

// ---- text hunks (TS, Python, anything) ---------------------------------------

func splitLines(b []byte) []string { return strings.Split(string(b), "\n") }

// revertHunks puts the picked hunks of head back to their base text.
func revertHunks(head []byte, hs []hunk, pick func(i int) bool) []byte {
	lines := splitLines(head)
	idx := make([]int, 0, len(hs))
	for i := range hs {
		if pick(i) {
			idx = append(idx, i)
		}
	}
	sort.Slice(idx, func(a, b int) bool { return hs[idx[a]].NewStart > hs[idx[b]].NewStart })
	for _, i := range idx {
		h := hs[i]
		at, n := h.NewStart-1, len(h.New)
		if n == 0 {
			at = h.NewStart // -U0 pure deletion: start is the line before
		}
		if at < 0 {
			at = 0
		}
		if at+n > len(lines) {
			continue
		}
		nl := append(append(append([]string{}, lines[:at]...), h.Old...), lines[at+n:]...)
		lines = nl
	}
	return []byte(strings.Join(lines, "\n"))
}

// keepInFine says the finer revert keeps this hunk at head: only import
// lines, or a pure addition that opens a new top-level declaration.
func keepInFine(h hunk, p langPatterns) bool {
	allMatch := func(ls []string, re interface{ MatchString(string) bool }) bool {
		any := false
		for _, l := range ls {
			if strings.TrimSpace(l) == "" {
				continue
			}
			if !re.MatchString(l) {
				return false
			}
			any = true
		}
		return any
	}
	if p.importLine != nil && len(h.New) > 0 && allMatch(h.New, p.importLine) && (len(h.Old) == 0 || allMatch(h.Old, p.importLine)) {
		return true
	}
	if p.topDecl != nil && len(h.Old) == 0 {
		for _, l := range h.New {
			if strings.TrimSpace(l) == "" {
				continue
			}
			return p.topDecl.MatchString(l) || (p.memberDecl != nil && p.memberDecl.MatchString(l) && !ctrlKeyword.MatchString(l))
		}
	}
	return false
}

// ctrlKeyword: a line opening a control block, which memberDecl's method shape
// would otherwise match (`  if (x) {`).
var ctrlKeyword = regexp.MustCompile(`^\s*(?:if|for|while|switch|catch|with|elif|else|try|except|finally|return)\b`)
