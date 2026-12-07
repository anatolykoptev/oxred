// SPDX-License-Identifier: Apache-2.0

package main

// Line mutants: a review-only mutation pass at head. Each mutant changes one
// changed Go production line with one of four fixed operators; only the
// diff-derived tests that passed at head run against it. A mutant no test
// kills is a surviving_mutant finding, gated only by an explicit
// --fail-on surviving_mutant: the pass never changes the verdict or the exit
// code. It is separate from the single-unit mutants rung of the revert
// ladder (the `mutants` JSON array) and reports under `line_mutants`.

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// lineMutant is one edited head source: File is the repo-relative path,
// Line the 1-based anchor line, Op the operator, From/To the original and
// replacement text of the edited range, Content the whole edited file
// (imports fixed, verified to parse).
type lineMutant struct {
	File         string
	Line         int
	Op, From, To string
	Content      []byte
}

// lineMutantOpRank is the fixed operator rank order of the pass.
var lineMutantOpRank = map[string]int{
	"flip_comparison":  0,
	"negate_condition": 1,
	"zero_return":      2,
	"delete_statement": 3,
}

// comparisonTwin maps a comparison operator to its boundary twin.
func comparisonTwin(op token.Token) (string, bool) {
	switch op {
	case token.LSS:
		return "<=", true
	case token.LEQ:
		return "<", true
	case token.GTR:
		return ">=", true
	case token.GEQ:
		return ">", true
	case token.EQL:
		return "!=", true
	case token.NEQ:
		return "==", true
	}
	return "", false
}

// isZeroLit: nil, 0, "" or false — a return of these already is the zero
// result, so a zero_return mutant of it would be equivalent.
func isZeroLit(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "nil" || x.Name == "false"
	case *ast.BasicLit:
		switch x.Kind {
		case token.INT:
			return x.Value == "0"
		case token.STRING:
			if s, err := strconv.Unquote(x.Value); err == nil {
				return s == ""
			}
		}
	}
	return false
}

// goLineMutants emits the line mutants of src: only nodes whose anchor line
// is in changed become mutants, one mutant per operator. filename names the
// file for import fixing (the clone path in the pass, any name in a unit
// test). Mutants are deterministic: file, line, operator rank, then column
// (the AST walk order within a line).
func goLineMutants(filename string, src []byte, changed map[int]bool) ([]lineMutant, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	type edit struct {
		s, e         int // byte range of the edited range in src
		repl         string
		line         int
		op, from, to string
	}
	var edits []edit
	add := func(s, e int, repl, op string, line int) {
		if !changed[line] {
			return
		}
		edits = append(edits, edit{s: s, e: e, repl: repl, line: line, op: op,
			from: string(src[s:e]), to: repl})
	}
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	lineOf := func(p token.Pos) int { return fset.Position(p).Line }

	// stack of the nodes from the file root to the current one, so a
	// ReturnStmt can tell whether a FuncDecl or a FuncLit encloses it.
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if twin, ok := comparisonTwin(x.Op); ok {
				s := off(x.OpPos)
				add(s, s+len(x.Op.String()), twin, "flip_comparison", lineOf(x.OpPos))
			}
		case *ast.IfStmt, *ast.ForStmt:
			var cond ast.Expr
			switch c := n.(type) {
			case *ast.IfStmt:
				cond = c.Cond
			case *ast.ForStmt:
				cond = c.Cond
			}
			if cond != nil {
				s, e := off(cond.Pos()), off(cond.End())
				add(s, e, "!("+string(src[s:e])+")", "negate_condition", lineOf(cond.Pos()))
			}
		case *ast.ReturnStmt:
			if len(x.Results) == 0 || inFuncLit(stack[:len(stack)-1]) {
				return true
			}
			fn := enclosingFuncDecl(stack[:len(stack)-1])
			if fn == nil {
				return true
			}
			zs, ok := goZeroResults(src, fn.Type)
			if !ok || len(zs) == 0 {
				return true // named results, or nothing to replace
			}
			allZero := true
			for _, r := range x.Results {
				allZero = allZero && isZeroLit(r)
			}
			if allZero {
				return true // already zero: the mutant would be equivalent
			}
			s, e := off(x.Results[0].Pos()), off(x.Results[len(x.Results)-1].End())
			add(s, e, strings.Join(zs, ", "), "zero_return", lineOf(x.Pos()))
		case *ast.ExprStmt:
			if call, ok := x.X.(*ast.CallExpr); ok && !isPanicCall(call) {
				s, e := off(x.Pos()), off(x.End())
				add(s, e, "", "delete_statement", lineOf(x.Pos()))
			}
		case *ast.AssignStmt:
			if x.Tok != token.DEFINE {
				s, e := off(x.Pos()), off(x.End())
				add(s, e, "", "delete_statement", lineOf(x.Pos()))
			}
		case *ast.IncDecStmt:
			s, e := off(x.Pos()), off(x.End())
			add(s, e, "", "delete_statement", lineOf(x.Pos()))
		}
		return true
	})
	var out []lineMutant
	for _, ed := range edits {
		edited := append(append([]byte{}, src[:ed.s]...), ed.repl...)
		edited = append(edited, src[ed.e:]...)
		content, err := fixGoImports(filename, nil, edited)
		if err != nil {
			continue // does not parse (or cannot be import-fixed): drop silently
		}
		out = append(out, lineMutant{File: filename, Line: ed.line, Op: ed.op, From: ed.from, To: ed.to, Content: content})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return lineMutantOpRank[a.Op] < lineMutantOpRank[b.Op] // stable: walk order is column order
	})
	return out, nil
}

func inFuncLit(nodes []ast.Node) bool {
	for _, n := range nodes {
		if _, ok := n.(*ast.FuncLit); ok {
			return true
		}
	}
	return false
}

func enclosingFuncDecl(nodes []ast.Node) *ast.FuncDecl {
	for i := len(nodes) - 1; i >= 0; i-- {
		if fd, ok := nodes[i].(*ast.FuncDecl); ok {
			return fd
		}
	}
	return nil
}

func isPanicCall(call *ast.CallExpr) bool {
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "panic"
}

// sampleLineMutants picks indexes of n mutants when the cap is smaller: an
// even deterministic sample (i*n/cap for i in 0..cap-1). A cap of n or more
// keeps all, in order.
func sampleLineMutants(n, cap int) []int {
	if cap <= 0 {
		return nil
	}
	if n <= cap {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		return idx
	}
	idx := make([]int, cap)
	for i := range idx {
		idx[i] = i * n / cap
	}
	return idx
}

// lineMutants runs the review-only line mutation pass: at head, each mutant
// of a changed Go production line is applied alone and the diff-derived tests
// that passed at head run against it, a kill confirmed by one second run.
// --max-mutants caps this pass separately from the single-unit rung; the
// pass stops starting mutants once one --timeout has passed, so a caller's
// hard timeout still gets the verdict. A budget stop or a cancelled context
// keeps the partial counts and returns nil: the verdict already decided is
// printed, never turned into ERROR. A real runner error (the tree is not
// clean after a variant) stays an ERROR.
func (r *runner) lineMutants(ctx context.Context, t *tree) error {
	note := func(res string) {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "line_mutants", Result: res})
	}
	dynamicNote := func() {
		if n := r.lineMutantDynamicFiles(); n > 0 {
			note(fmt.Sprintf("not run for %d TypeScript/Python production files: no line operators exist for them", n))
		}
	}
	if r.rc.opt.noLineMutants {
		note("off: --no-line-mutants")
		return nil
	}
	ts := r.headPassing()
	if len(ts) == 0 {
		note("skipped: no diff-derived test passed at head")
		dynamicNote()
		return nil
	}
	var mutants []lineMutant
	for _, p := range r.prod {
		if r.status[p] != 'A' && r.status[p] != 'M' {
			continue
		}
		if codeLang(p) != "go" {
			continue
		}
		lines, err := r.changedLines(ctx, p)
		if err != nil {
			continue // no readable diff: no mutation sites for this file
		}
		src, ok := r.rc.bl.get(ctx, r.rc.head, p)
		if !ok {
			continue
		}
		changed := make(map[int]bool, len(lines))
		for _, l := range lines {
			changed[l] = true
		}
		ms, err := goLineMutants(filepath.Join(r.rc.wt, p), src, changed)
		if err != nil {
			continue
		}
		for i := range ms {
			ms[i].File = p
		}
		mutants = append(mutants, ms...)
	}
	if len(mutants) == 0 {
		note("skipped: no mutation site on the changed Go production lines")
		dynamicNote()
		return nil
	}
	generated := len(mutants)
	max := r.rc.opt.maxMutants
	order := sampleLineMutants(generated, max)
	units, only := r.unitsOf(ts), keysOf(ts)
	start := time.Now()
	killed, survived, notBuilt, unconfirmed := 0, 0, 0, 0
	var survivors []lineMutant
	stopped := false
	for _, i := range order {
		if stopped || ctx.Err() != nil || (max > 0 && time.Since(start) >= r.rc.opt.timeout) {
			stopped = true
			break
		}
		m := mutants[i]
		id := fmt.Sprintf("%s:%d %s: %s to %s", m.File, m.Line, m.Op,
			strings.Join(strings.Fields(m.From), " "), strings.Join(strings.Fields(m.To), " "))
		res, err := r.runVariant(ctx, t, variant{name: "line_mutant " + id, files: map[string][]byte{m.File: m.Content}, revert: true}, units, only)
		if err != nil {
			if ctx.Err() != nil {
				stopped = true
				break
			}
			return err
		}
		var cand []*target
		built := false
		for _, tg := range ts {
			g := res.get(tg.key, tg.unit)
			switch r.failKind(tg, g) {
			case oFail:
				cand = append(cand, tg)
				built = true
			case oPass, oSkip:
				built = true
			}
		}
		dead := !built // every target came back error/absent: the mutant did not compile
		isKill := false
		if len(cand) > 0 {
			again, err := r.runVariant(ctx, t, variant{name: "line_mutant " + id + "#confirm", files: map[string][]byte{m.File: m.Content}, revert: true}, r.unitsOf(cand), keysOf(cand))
			if err != nil {
				if ctx.Err() != nil {
					stopped = true
					break
				}
				return err
			}
			for _, tg := range cand {
				if r.failKind(tg, again.get(tg.key, tg.unit)) == oFail {
					isKill = true
				}
			}
		}
		switch {
		case isKill:
			killed++
		case dead:
			notBuilt++
		default:
			survived++
			survivors = append(survivors, m)
			if len(cand) > 0 {
				unconfirmed += len(cand) // failures that did not repeat count as survived
			}
		}
	}
	tried := killed + survived + notBuilt
	r.rep.LineMutants = &lineMutantReport{Generated: generated, Tried: tried, Killed: killed, Survived: survived, NotBuilt: notBuilt}
	res := fmt.Sprintf("%d generated, %d run (cap --max-mutants %d), %d killed, %d survived, %d did not build",
		generated, tried, max, killed, survived, notBuilt)
	if stopped {
		res += fmt.Sprintf(", stopped at the time budget after %d", tried)
	}
	if unconfirmed > 0 {
		res += fmt.Sprintf(", %d failures that did not repeat counted as survived", unconfirmed)
	}
	note(res)
	dynamicNote()
	for _, m := range survivors {
		r.add("surviving_mutant", m.File, m.Line, "", fmt.Sprintf("%s: %s to %s", m.Op, m.From, m.To),
			"no diff-derived test fails when this line is changed this way")
		r.rep.Findings[len(r.rep.Findings)-1].Review = true
	}
	return nil
}

// lineMutantDynamicFiles: TypeScript/Python production files in the diff the
// line pass has no operators for.
func (r *runner) lineMutantDynamicFiles() int {
	n := 0
	for _, p := range r.prod {
		if r.status[p] != 'A' && r.status[p] != 'M' {
			continue
		}
		if l := codeLang(p); l == "ts" || l == "py" {
			n++
		}
	}
	return n
}
