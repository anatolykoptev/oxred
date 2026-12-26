// SPDX-License-Identifier: Apache-2.0

package main

// Equivalence of a surviving boundary mutant (> and >=, < and <=). Such a
// mutant differs from the original only when both operands are equal, so it is
// the same program when both branches then have the same effect. Only the head
// file is type-checked, without its imports: whatever stays unresolved proves
// nothing. Before reporting a proof we also check for package-wide
// shadowing of predeclared names in the original tree.

import (
	"context"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
)

const (
	equivalenceProven    = "equivalent"
	equivalenceCandidate = "candidate"

	reasonEqualReturns     = "equal_return_values"
	reasonNoopAssignment   = "noop_assignment"
	reasonEqualAssignments = "equal_assignments"
	reasonSingleJoin       = "single_element_join_fallback"
)

// classifyEquivalence judges mutant m of the head source src. The status is
// "equivalent" for a static proof, "candidate" for a shape a reviewer should
// look at (never a proof) and "" for everything else.
func classifyEquivalence(src []byte, m lineMutant, sizes types.Sizes) (status, reason string) {
	if sizes == nil {
		return "", ""
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "head.go", src, parser.SkipObjectResolution)
	if err != nil {
		return "", ""
	}
	var site *ast.BinaryExpr
	var guard *ast.IfStmt
	ast.Inspect(f, func(n ast.Node) bool {
		if b, ok := n.(*ast.BinaryExpr); ok {
			if p := fset.PositionFor(b.OpPos, false); p.Line == m.Line && p.Column == m.Column {
				site = b
			}
		}
		return true
	})
	if site == nil || !isBoundarySwap(site.Op, m) {
		return "", ""
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.IfStmt); ok && s.Cond.Pos() <= site.Pos() && site.End() <= s.Cond.End() {
			guard = s
		}
		return true
	})
	if guard == nil {
		return "", ""
	}
	list, at := enclosingList(f, guard)

	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{},
		Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Sizes: sizes, Error: func(error) {}} // imports and siblings are absent: errors are expected
	pkg, _ := conf.Check(f.Name.Name, fset, []*ast.File{f}, info)
	c := &equivalenceCheck{file: f, pkg: pkg, info: info}

	var next ast.Stmt
	if at >= 0 && at+1 < len(list) {
		next = list[at+1]
	}
	if reason := c.provenReason(guard, site, next); reason != "" {
		return equivalenceProven, reason
	}
	if at >= 0 && c.singleJoin(guard, site, list, at) {
		return equivalenceCandidate, reasonSingleJoin
	}
	return "", ""
}

func boundaryMutant(m lineMutant) bool {
	for op := range comparisonSwaps {
		if isBoundarySwap(op, m) {
			return true
		}
	}
	return false
}

func isBoundarySwap(op token.Token, m lineMutant) bool {
	switch op {
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		sw := comparisonSwaps[op]
		return m.Op == famComparison+"/"+sw.rule && m.From == op.String() && m.To == sw.to
	}
	return false
}

// enclosingList returns the statement list holding s and its index, or -1
// (an else-if or a labelled statement).
func enclosingList(f *ast.File, s ast.Stmt) (list []ast.Stmt, at int) {
	at = -1
	ast.Inspect(f, func(n ast.Node) bool {
		var l []ast.Stmt
		switch n := n.(type) {
		case *ast.BlockStmt:
			l = n.List
		case *ast.CaseClause:
			l = n.Body
		case *ast.CommClause:
			l = n.Body
		}
		if i := slices.Index(l, s); i >= 0 {
			list, at = l, i
		}
		return at < 0
	})
	return list, at
}

type equivalenceCheck struct {
	file *ast.File
	pkg  *types.Package
	info *types.Info
}

// obj resolves an identifier expression; nil for anything else.
func (c *equivalenceCheck) obj(e ast.Expr) types.Object {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok {
		return nil
	}
	if o := c.info.Uses[id]; o != nil {
		return o
	}
	return c.info.Defs[id]
}

// ---- proof ---------------------------------------------------------------------

// boundaryOperand is one side of the comparison: a local variable or an
// integer constant. Exactly one field is set.
type boundaryOperand struct {
	v *types.Var
	k constant.Value
}

// operand accepts only predeclared integer types: no float (NaN, -0), named
// type or type parameter, and no expression that could have an effect.
func (c *equivalenceCheck) operand(e ast.Expr) (boundaryOperand, bool) {
	tv := c.info.Types[ast.Unparen(e)]
	b, ok := types.Unalias(tv.Type).(*types.Basic)
	if tv.Type == nil || !ok || b.Info()&types.IsInteger == 0 {
		return boundaryOperand{}, false
	}
	if tv.Value != nil {
		return boundaryOperand{k: tv.Value}, tv.Value.Kind() == constant.Int
	}
	v, ok := c.obj(e).(*types.Var)
	return boundaryOperand{v: v}, ok && c.private(v)
}

// private: a local variable no other goroutine or closure can reach, neither
// captured by a function literal nor address-taken.
func (c *equivalenceCheck) private(v *types.Var) bool {
	if v.Parent() == nil || v.Parent() == c.pkg.Scope() {
		return false
	}
	ok := true
	ast.Inspect(c.file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			if v.Pos() < n.Pos() || v.Pos() >= n.End() {
				ok = ok && !c.mentions(n, v)
			}
		case *ast.UnaryExpr:
			ok = ok && (n.Op != token.AND || c.obj(n.X) != v)
		}
		return ok
	})
	return ok
}

func (c *equivalenceCheck) mentions(n ast.Node, o types.Object) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && c.info.Uses[id] == o {
			found = true
		}
		return !found
	})
	return found
}

// provenReason names why both branches of s agree when the operands of site,
// its whole condition, are equal; "" when that is not proven. next is the
// statement right after s.
func (c *equivalenceCheck) provenReason(s *ast.IfStmt, site *ast.BinaryExpr, next ast.Stmt) string {
	if ast.Unparen(s.Cond) != ast.Expr(site) {
		return ""
	}
	x, okX := c.operand(site.X)
	y, okY := c.operand(site.Y)
	if !okX || !okY || x.v == nil && y.v == nil {
		return ""
	}
	other := next
	if s.Else != nil {
		other = onlyStmt(s.Else)
	}
	then := onlyStmt(s.Body)
	if a, ok := then.(*ast.ReturnStmt); ok {
		b, ok := other.(*ast.ReturnStmt)
		if !ok || len(a.Results) == 0 || len(a.Results) != len(b.Results) {
			return ""
		}
		for i := range a.Results {
			if !c.agree(a.Results[i], b.Results[i], x, y) {
				return ""
			}
		}
		return reasonEqualReturns
	}
	lhs, rhs, ok := plainAssign(then)
	if !ok {
		return ""
	}
	v, ok := c.obj(lhs).(*types.Var)
	if !ok {
		return ""
	}
	if s.Else == nil {
		if (v == x.v || v == y.v) && c.isBoundary(rhs, x, y) {
			return reasonNoopAssignment
		}
		return ""
	}
	lhs2, rhs2, ok := plainAssign(other)
	if ok && c.obj(lhs2) == types.Object(v) && c.agree(rhs, rhs2, x, y) {
		return reasonEqualAssignments
	}
	return ""
}

// agree: a and b have one type and, with x == y, one value. The type matters
// because the destination may be an interface.
func (c *equivalenceCheck) agree(a, b ast.Expr, x, y boundaryOperand) bool {
	ta, tb := c.info.Types[ast.Unparen(a)], c.info.Types[ast.Unparen(b)]
	if ta.Type == nil || tb.Type == nil || !types.Identical(ta.Type, tb.Type) {
		return false
	}
	if c.isBoundary(a, x, y) && c.isBoundary(b, x, y) {
		return true
	}
	if ta.Value != nil && tb.Value != nil {
		return constant.Compare(ta.Value, token.EQL, tb.Value)
	}
	o := c.obj(a)
	return o != nil && o == c.obj(b)
}

// isBoundary: with x == y, e has that same value. A negated operand counts
// when the boundary is the constant zero.
func (c *equivalenceCheck) isBoundary(e ast.Expr, x, y boundaryOperand) bool {
	e = ast.Unparen(e)
	if k := c.info.Types[e].Value; k != nil {
		return k.Kind() == constant.Int &&
			(x.k != nil && constant.Compare(k, token.EQL, x.k) || y.k != nil && constant.Compare(k, token.EQL, y.k))
	}
	zero := x.k != nil && constant.Sign(x.k) == 0 || y.k != nil && constant.Sign(y.k) == 0
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.SUB && zero {
		e = u.X
	}
	v, ok := c.obj(e).(*types.Var)
	return ok && (v == x.v || v == y.v)
}

// onlyStmt is the single statement of a block, or nil.
func onlyStmt(s ast.Stmt) ast.Stmt {
	if b, ok := s.(*ast.BlockStmt); ok && len(b.List) == 1 {
		return b.List[0]
	}
	return nil
}

func plainAssign(s ast.Stmt) (lhs, rhs ast.Expr, ok bool) {
	a, ok := s.(*ast.AssignStmt)
	if !ok || a.Tok != token.ASSIGN || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return nil, nil, false
	}
	return a.Lhs[0], a.Rhs[0], true
}

// ---- candidate -----------------------------------------------------------------

// singleJoin recognises a multi-element guard whose body, run for a single
// element, rebuilds what the later nil fallback produces:
//
//	n := len(parts)
//	var out []string
//	if n > 1 && ok(seps) && all(parts[1:]) {
//		out = append(out, canon(sign+strings.Join(parts, "")))
//	}
//	if out == nil {
//		if n == 1 { out = []string{canon(text)} } else { out = []string{text} }
//	}
//
// That sign+parts[0] equals text, and that the helpers accept one element, is
// not checked: this is a hint for a reviewer only.
func (c *equivalenceCheck) singleJoin(s *ast.IfStmt, site *ast.BinaryExpr, list []ast.Stmt, at int) bool {
	n := c.obj(site.X)
	terms := conjuncts(s.Cond)
	if n == nil || s.Init != nil || s.Else != nil || len(terms) < 2 ||
		terms[0] != ast.Expr(site) || !c.comparesOne(site, token.GTR, n) {
		return false
	}
	lhs, rhs, ok := plainAssign(onlyStmt(s.Body))
	if !ok {
		return false
	}
	out := c.obj(lhs)
	add, args := identCall(rhs)
	if out == nil || add == nil || add.Name != "append" || len(args) != 2 || c.obj(args[0]) != out {
		return false
	}
	canon, args := identCall(args[1])
	if canon == nil || len(args) != 1 {
		return false
	}
	sum, ok := ast.Unparen(args[0]).(*ast.BinaryExpr)
	if !ok || sum.Op != token.ADD || c.obj(sum.X) == nil {
		return false
	}
	parts := c.joined(sum.Y)
	if parts == nil || !c.callsOnly(terms[1:], parts) {
		return false
	}
	isNil, counted := false, false
	for _, st := range list[:at] {
		switch {
		case declaresNilStrings(st, c, out):
			isNil = true
		case c.countsLen(st, n, parts):
			counted = true
		case c.writes(st, out) || c.writes(st, n) || counted && c.writes(st, parts):
			return false
		}
	}
	if !isNil || !counted {
		return false
	}
	for _, st := range list[at+1:] {
		next, ok := st.(*ast.IfStmt)
		if !ok || next.Init != nil || next.Else != nil {
			return false
		}
		if c.nilFallback(next, out, n, c.obj(sum.X), canon) {
			return true
		}
		// anything in between must not run for a single element
		if !c.comparesOne(conjuncts(next.Cond)[0], token.GTR, n) {
			return false
		}
	}
	return false
}

func conjuncts(e ast.Expr) []ast.Expr {
	e = ast.Unparen(e)
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.LAND {
		return append(conjuncts(b.X), conjuncts(b.Y)...)
	}
	return []ast.Expr{e}
}

// comparesOne: e is `n op 1`.
func (c *equivalenceCheck) comparesOne(e ast.Expr, op token.Token, n types.Object) bool {
	b, ok := ast.Unparen(e).(*ast.BinaryExpr)
	return ok && b.Op == op && c.obj(b.X) == n && isLiteral(b.Y, "1")
}

func isLiteral(e ast.Expr, text string) bool {
	l, ok := ast.Unparen(e).(*ast.BasicLit)
	return ok && l.Value == text
}

// identCall is the callee and arguments of a plain f(...) call, or nil.
func identCall(e ast.Expr) (*ast.Ident, []ast.Expr) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || call.Ellipsis.IsValid() {
		return nil, nil
	}
	id, _ := ast.Unparen(call.Fun).(*ast.Ident)
	return id, call.Args
}

// joined is the slice variable of strings.Join(parts, ""), or nil.
func (c *equivalenceCheck) joined(e ast.Expr) types.Object {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 2 || !isLiteral(call.Args[1], `""`) {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Join" {
		return nil
	}
	if p, ok := c.obj(sel.X).(*types.PkgName); !ok || p.Imported().Path() != "strings" {
		return nil
	}
	return c.obj(call.Args[0])
}

// callsOnly: every term is a plain call and one of them takes parts[1:],
// which is empty for a single element.
func (c *equivalenceCheck) callsOnly(terms []ast.Expr, parts types.Object) bool {
	tail := false
	for _, t := range terms {
		fn, args := identCall(t)
		if fn == nil {
			return false
		}
		if len(args) == 1 {
			s, ok := ast.Unparen(args[0]).(*ast.SliceExpr)
			tail = tail || ok && c.obj(s.X) == parts && s.High == nil && s.Low != nil && isLiteral(s.Low, "1")
		}
	}
	return tail
}

// declaresNilStrings: st is a var declaration of out as []string without a value.
func declaresNilStrings(st ast.Stmt, c *equivalenceCheck, out types.Object) bool {
	d, ok := st.(*ast.DeclStmt)
	if !ok {
		return false
	}
	g, ok := d.Decl.(*ast.GenDecl)
	if !ok || g.Tok != token.VAR {
		return false
	}
	for _, sp := range g.Specs {
		v, ok := sp.(*ast.ValueSpec)
		if ok && len(v.Values) == 0 && isStringSlice(v.Type) &&
			slices.ContainsFunc(v.Names, func(id *ast.Ident) bool { return c.info.Defs[id] == out }) {
			return true
		}
	}
	return false
}

func isStringSlice(e ast.Expr) bool {
	a, ok := e.(*ast.ArrayType)
	if !ok || a.Len != nil {
		return false
	}
	id, ok := a.Elt.(*ast.Ident)
	return ok && id.Name == "string"
}

// countsLen: st is `n := len(parts)`.
func (c *equivalenceCheck) countsLen(st ast.Stmt, n, parts types.Object) bool {
	a, ok := st.(*ast.AssignStmt)
	if !ok || a.Tok != token.DEFINE || len(a.Lhs) != 1 || len(a.Rhs) != 1 || c.obj(a.Lhs[0]) != n {
		return false
	}
	fn, args := identCall(a.Rhs[0])
	return fn != nil && fn.Name == "len" && len(args) == 1 && c.obj(args[0]) == parts
}

// writes: n assigns o or an element of it, or takes its address.
func (c *equivalenceCheck) writes(n ast.Node, o types.Object) bool {
	found := false
	target := func(e ast.Expr) {
		if e == nil {
			return
		}
		if ix, ok := ast.Unparen(e).(*ast.IndexExpr); ok {
			e = ix.X
		}
		found = found || c.obj(e) == o
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				target(l)
			}
		case *ast.IncDecStmt:
			target(n.X)
		case *ast.RangeStmt:
			target(n.Key)
			target(n.Value)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				target(n.X)
			}
		}
		return !found
	})
	return found
}

// nilFallback: s fills a nil out with canon(text) for one element and with
// the plain text otherwise. canon may live in a sibling file, so it is matched
// by name and by whatever it resolves to here.
func (c *equivalenceCheck) nilFallback(s *ast.IfStmt, out, n, sign types.Object, canon *ast.Ident) bool {
	cond, ok := ast.Unparen(s.Cond).(*ast.BinaryExpr)
	if !ok || cond.Op != token.EQL || c.obj(cond.X) != out {
		return false
	}
	if _, ok := c.obj(cond.Y).(*types.Nil); !ok {
		return false
	}
	in, ok := onlyStmt(s.Body).(*ast.IfStmt)
	if !ok || in.Init != nil || in.Else == nil || !c.comparesOne(in.Cond, token.EQL, n) {
		return false
	}
	fn, args := identCall(c.onlyElement(onlyStmt(in.Body), out))
	if fn == nil || fn.Name != canon.Name || c.obj(fn) != c.obj(canon) || len(args) != 1 {
		return false
	}
	text := c.obj(args[0])
	plain := c.onlyElement(onlyStmt(in.Else), out)
	return text != nil && text != sign && plain != nil && c.obj(plain) == text
}

// onlyElement is e of `out = []string{e}`, or nil.
func (c *equivalenceCheck) onlyElement(s ast.Stmt, out types.Object) ast.Expr {
	lhs, rhs, ok := plainAssign(s)
	if !ok || c.obj(lhs) != out {
		return nil
	}
	lit, ok := ast.Unparen(rhs).(*ast.CompositeLit)
	if !ok || !isStringSlice(lit.Type) || len(lit.Elts) != 1 {
		return nil
	}
	return lit.Elts[0]
}

// A package can redefine an integer type (even as a floating-point type)
// in another file. Inspect head declarations once per directory with a
// potential proof. Unknown build tags are handled conservatively.
func (t *tree) predeclaredNamesIntact(ctx context.Context, dir string) bool {
	for path, entry := range t.index {
		if !strings.HasSuffix(path, ".go") || filepath.Dir(path) != dir {
			continue
		}
		if entry.mode != "100644" && entry.mode != "100755" {
			return false
		}
		src, ok := t.bl.get(ctx, t.head, path)
		if !ok {
			return false
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return false
		}
		for _, d := range file.Decls {
			switch decl := d.(type) {
			case *ast.FuncDecl:
				if decl.Recv == nil && types.Universe.Lookup(decl.Name.Name) != nil {
					return false
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if types.Universe.Lookup(s.Name.Name) != nil {
							return false
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if types.Universe.Lookup(id.Name) != nil {
								return false
							}
						}
					}
				}
			}
		}
	}
	return t.index != nil
}
