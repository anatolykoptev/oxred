// SPDX-License-Identifier: Apache-2.0

package main

// Line mutants: a mutation pass at head. Every changed Go
// production line is mutated with one of four operator families and each
// mutant is applied alone to the diff-derived tests that passed at head; a
// mutant they do not kill is rechecked once against the package's whole test
// set: a mutant no test kills is a surviving_mutant finding, one only a
// pre-existing test kills is counted as killed_by_existing and, when that
// holds for every survivor of a line, a possibly_duplicate_test note. Only
// a confirmed kill by the test itself can resolve a revert-build gap.
// Survivor findings gate only through an explicit
// --fail-on surviving_mutant. It sits beside, not inside, the single-unit
// mutants rung of the revert ladder (the `mutants` JSON array).
//
// Portions derived from go-mutants, Apache-2.0, Copyright (c) 2026
// go-mutants contributors, commit e7e4105e82f9: the comparison,
// condition-negation, return-replacement and statement-deletion operator
// tables, their emit rules and the skip regions below (see NOTICE and
// docs/limits.md for what is deliberately left out). Execution stays with
// oxred: runVariant, the sandbox, the budget, the two-run confirmation and
// the clean-tree check.

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// lineMutant is one edited head source: File is the repo-relative path, Line
// the 1-based line the mutation starts on, Op the ported operator
// (family/rule), From/To the original and replacement text of the edited
// range, Content the whole edited file (imports fixed, verified to parse).
type lineMutant struct {
	File         string
	Line, Column int
	Op, From, To string
	Content      []byte
}

// The ported operator families. An op name is family + "/" + rule.
const (
	famComparison        = "comparison"
	famConditionNegation = "condition-negation"
	famReturnReplacement = "return-replacement"
	famStatementDeletion = "statement-deletion"
)

// comparisonSwaps is the ported comparison table: each operator, its rule
// name and its boundary twin. The edited range is the operator token.
var comparisonSwaps = map[token.Token]struct{ rule, to string }{
	token.EQL: {"eq-to-neq", "!="},
	token.NEQ: {"neq-to-eq", "=="},
	token.LSS: {"lt-to-le", "<="},
	token.LEQ: {"le-to-lt", "<"},
	token.GTR: {"gt-to-ge", ">="},
	token.GEQ: {"ge-to-gt", ">"},
}

// returnRules maps a replacement text to its return-replacement rule.
var returnRules = map[string]string{
	"0":     "return-zero-numeric",
	`""`:    "return-empty-string",
	"true":  "return-true",
	"false": "return-false",
	"nil":   "return-nil",
}

// numericResults are the universe basic numeric types a result can be
// declared as. A named, qualified or generic result type, and `error`, need
// go/types and emit nothing (docs/limits.md).
var numericResults = map[string]bool{
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true,
	"uintptr": true, "byte": true, "rune": true,
	"float32": true, "float64": true, "complex64": true, "complex128": true,
}

// generatedMarker is the header a generated file carries.
var generatedMarker = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// isGenerated reports the reference's generated-file marker: a comment before
// the package clause holding "Code generated ... DO NOT EDIT.".
func isGenerated(f *ast.File) bool {
	for _, group := range f.Comments {
		for _, c := range group.List {
			if c.Pos() > f.Package {
				return false
			}
			if generatedMarker.MatchString(c.Text) {
				return true
			}
		}
	}
	return false
}

// importsC: a file importing "C" is skipped whole (the reference refuses a
// cgo package).
func importsC(f *ast.File) bool {
	for _, im := range f.Imports {
		if p, err := strconv.Unquote(im.Path.Value); err == nil && p == "C" {
			return true
		}
	}
	return false
}

// ---- skip regions --------------------------------------------------------------

// lineMutSkip is a byte range no mutation lands in: the reference's
// suppressions (a const declaration, an array length, a package-level var
// initialiser, a type-parameter list, a goto). Only an anchor inside the
// range is skipped.
type lineMutSkip struct{ start, end int }

func lineMutSkips(f *ast.File, pos func(token.Pos) int) []lineMutSkip {
	out := packageVarInits(f, pos)
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GenDecl:
			if x.Tok == token.CONST {
				out = append(out, lineMutSkip{pos(x.Pos()), pos(x.End())})
			}
		case *ast.ArrayType:
			if x.Len != nil {
				out = append(out, lineMutSkip{pos(x.Len.Pos()), pos(x.Len.End())})
			}
		case *ast.FuncDecl:
			if x.Type != nil && x.Type.TypeParams != nil {
				out = append(out, lineMutSkip{pos(x.Type.TypeParams.Pos()), pos(x.Type.TypeParams.End())})
			}
		case *ast.TypeSpec:
			if x.TypeParams != nil {
				out = append(out, lineMutSkip{pos(x.TypeParams.Pos()), pos(x.TypeParams.End())})
			}
		case *ast.BranchStmt:
			if x.Tok == token.GOTO {
				out = append(out, lineMutSkip{pos(x.Pos()), pos(x.End())})
			}
		}
		return true
	})
	return out
}

// packageVarInits: the value expressions of package-level var declarations.
func packageVarInits(f *ast.File, pos func(token.Pos) int) []lineMutSkip {
	var out []lineMutSkip
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.VAR {
			continue
		}
		for _, s := range g.Specs {
			if v, ok := s.(*ast.ValueSpec); ok && len(v.Values) > 0 {
				out = append(out, lineMutSkip{pos(v.Values[0].Pos()), pos(v.Values[len(v.Values)-1].End())})
			}
		}
	}
	return out
}

// ---- generation ----------------------------------------------------------------

// lineMutEdit is one proposed replacement of a byte range of the head source.
// start/end are the edited range, line/col its anchor, op/repl the operator
// and the replacement text.
type lineMutEdit struct {
	start, end int
	line, col  int
	op, repl   string
}

// before orders two edits by (line, column); equal anchors compare false and
// the stable sort keeps the walk's emission order, the reference's order
// (return-true before return-false on one result).
func (e lineMutEdit) before(o lineMutEdit) bool {
	switch {
	case e.line != o.line:
		return e.line < o.line
	case e.col != o.col:
		return e.col < o.col
	}
	return false
}

// lineMutGen walks one parsed file and collects the edits of its changed
// lines. A site is a node whose range STARTS on a changed line; Line is that
// line.
type lineMutGen struct {
	fset    *token.FileSet
	src     []byte
	changed map[int]bool
	skips   []lineMutSkip
	stack   []ast.Node
	edits   []lineMutEdit
}

func (g *lineMutGen) off(p token.Pos) int { return g.fset.Position(p).Offset }

// lineOf and colOf read the PHYSICAL position (PositionFor with adjusted=false):
// the diff's changed lines are physical line numbers of the file on disk and a
// //line directive only renames the logical lines — matching or reporting by
// the adjusted position would miss a changed site or mutate an unchanged one.
func (g *lineMutGen) lineOf(p token.Pos) int { return g.fset.PositionFor(p, false).Line }
func (g *lineMutGen) colOf(p token.Pos) int  { return g.fset.PositionFor(p, false).Column }

func (g *lineMutGen) suppressed(start int) bool {
	for _, s := range g.skips {
		if start >= s.start && start < s.end {
			return true
		}
	}
	return false
}

// at records one edit of the whole node, replaced by repl (from is its
// original text). Anchors on an unchanged line, past the end of the file or
// inside a skip region are dropped.
func (g *lineMutGen) at(node ast.Node, repl, op string) {
	p := node.Pos()
	s, e := g.off(p), g.off(node.End())
	if e > len(g.src) || g.suppressed(s) || !g.changed[g.lineOf(p)] {
		return
	}
	g.edits = append(g.edits, lineMutEdit{start: s, end: e, line: g.lineOf(p), col: g.colOf(p), op: op, repl: repl})
}

// atRange records one edit of [s, e), the operator anchored at pos.
func (g *lineMutGen) atRange(s, e int, pos token.Pos, repl, op string) {
	if e > len(g.src) || g.suppressed(s) || !g.changed[g.lineOf(pos)] {
		return
	}
	g.edits = append(g.edits, lineMutEdit{start: s, end: e, line: g.lineOf(pos), col: g.colOf(pos), op: op, repl: repl})
}

// goLineMutants emits the line mutants of src: for every operator site whose
// anchor line is in changed, one mutant holding the whole edited file, with
// the imports fixed so an import the mutation made unused does not break the
// build. Text that does not parse after the edit is dropped silently.
// filename names the file: the clone path in the pass (imports resolve
// against it), any name in a unit test. Mutants come in (line, column,
// operator) order; two operators on one anchor keep the walk's emission
// order, as the reference lists them.
func goLineMutants(filename string, src []byte, changed map[int]bool) ([]lineMutant, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	if isGenerated(f) || importsC(f) {
		return nil, nil
	}
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	g := &lineMutGen{fset: fset, src: src, changed: changed, skips: lineMutSkips(f, off)}
	ast.Inspect(f, g.visit)
	slices.SortStableFunc(g.edits, func(a, b lineMutEdit) int {
		switch {
		case a.before(b):
			return -1
		case b.before(a):
			return 1
		}
		return 0
	})
	var out []lineMutant
	for _, ed := range g.edits {
		content, err := fixGoImports(filename, nil, g.apply(ed))
		if err != nil {
			continue // the edited text does not parse: no mutant
		}
		out = append(out, lineMutant{File: filename, Line: ed.line, Column: ed.col, Op: ed.op,
			From: string(src[ed.start:ed.end]), To: ed.repl, Content: content})
	}
	return out, nil
}

// apply replaces one byte range of the head source.
func (g *lineMutGen) apply(ed lineMutEdit) []byte {
	out := append(append([]byte{}, g.src[:ed.start]...), ed.repl...)
	return append(out, g.src[ed.end:]...)
}

// ---- the walk ------------------------------------------------------------------

func (g *lineMutGen) visit(n ast.Node) bool {
	if n == nil {
		g.stack = g.stack[:len(g.stack)-1]
		return false
	}
	g.stack = append(g.stack, n)
	switch x := n.(type) {
	case *ast.BinaryExpr:
		g.comparison(x)
	case *ast.UnaryExpr:
		g.negation(x)
	case *ast.IfStmt:
		g.condition(x.Cond, "negate-condition")
	case *ast.ForStmt:
		g.condition(x.Cond, "negate-loop-condition")
	case *ast.ReturnStmt:
		g.returns(x)
	case *ast.ExprStmt:
		g.deletableCall(x)
	case *ast.AssignStmt:
		if x.Tok == token.ASSIGN { // never := or +=
			g.deletion(x, "delete-assignment")
		}
	case *ast.IncDecStmt:
		g.deletion(x, "delete-incdec")
	}
	return true
}

// ancestors: the nodes from the file root down to the current one, the
// current one excluded.
func (g *lineMutGen) ancestors() []ast.Node { return g.stack[:len(g.stack)-1] }

func (g *lineMutGen) comparison(x *ast.BinaryExpr) {
	sw, ok := comparisonSwaps[x.Op]
	if !ok {
		return
	}
	s := g.off(x.OpPos)
	g.atRange(s, s+len(x.Op.String()), x.OpPos, sw.to, famComparison+"/"+sw.rule)
}

func (g *lineMutGen) negation(x *ast.UnaryExpr) {
	if x.Op != token.NOT {
		return
	}
	g.at(x, string(g.src[g.off(x.X.Pos()):g.off(x.X.End())]), famConditionNegation+"/remove-negation")
}

func (g *lineMutGen) condition(cond ast.Expr, rule string) {
	if cond == nil {
		return
	}
	g.at(cond, "!("+string(g.src[g.off(cond.Pos()):g.off(cond.End())])+")", famConditionNegation+"/"+rule)
}

func (g *lineMutGen) deletableCall(x *ast.ExprStmt) {
	call, ok := x.X.(*ast.CallExpr)
	if !ok || isPanicCall(call) {
		return
	}
	g.deletion(x, "delete-call-statement")
}

func (g *lineMutGen) deletion(n ast.Node, rule string) {
	g.at(n, "", famStatementDeletion+"/"+rule)
}

func isPanicCall(call *ast.CallExpr) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	return ok && id.Name == "panic"
}

// returns replaces each result of a ReturnStmt directly inside a FuncDecl
// (never inside a FuncLit) whose declared result count equals the return's.
func (g *lineMutGen) returns(x *ast.ReturnStmt) {
	if len(x.Results) == 0 {
		return
	}
	anc := g.ancestors()
	if inFuncLit(anc) {
		return
	}
	fn := enclosingFuncDecl(anc)
	if fn == nil || fn.Type.Results == nil {
		return
	}
	decls := resultTypes(fn.Type.Results)
	if len(decls) != len(x.Results) {
		return
	}
	for i, res := range x.Results {
		g.returnReplacement(res, decls[i])
	}
}

func (g *lineMutGen) returnReplacement(value, declared ast.Expr) {
	for _, repl := range zeroResults(declared) {
		from := string(g.src[g.off(value.Pos()):g.off(value.End())])
		if from == repl || sameConstant(from, repl) {
			continue // the mutant would be the same program
		}
		g.at(value, repl, famReturnReplacement+"/"+returnRules[repl])
	}
}

// zeroResults lists the replacement texts a declared result type has: a
// numeric `0`, a string `""`, a bool both `true` and `false`, a pointer,
// slice, map, channel, function or the empty interface `nil`. Everything else
// — `error`, a named, qualified or generic type, an array, an interface with
// methods — emits nothing: the reference decides those with go/types.
func zeroResults(declared ast.Expr) []string {
	switch t := declared.(type) {
	case *ast.Ident:
		switch {
		case numericResults[t.Name]:
			return []string{"0"}
		case t.Name == "string":
			return []string{`""`}
		case t.Name == "bool":
			return []string{"true", "false"}
		case t.Name == "any":
			return []string{"nil"}
		}
	case *ast.StarExpr:
		return []string{"nil"}
	case *ast.ArrayType:
		if t.Len == nil {
			return []string{"nil"}
		}
	case *ast.MapType, *ast.ChanType, *ast.FuncType:
		return []string{"nil"}
	case *ast.InterfaceType:
		if len(t.Methods.List) == 0 {
			return []string{"nil"}
		}
	}
	return nil
}

// resultTypes is the declared type of every result position, one entry per
// name of a grouped field (`(a, b int)` is two int results).
func resultTypes(rs *ast.FieldList) []ast.Expr {
	var out []ast.Expr
	for _, f := range rs.List {
		for range max(1, len(f.Names)) {
			out = append(out, f.Type)
		}
	}
	return out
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

// sameConstant: does text already spell the replacement? A `false` result gets
// no return-false, an empty string no return-empty-string, `nil` no
// return-nil and `0` no return-zero-numeric.
func sameConstant(text, repl string) bool {
	t := strings.TrimSpace(text)
	for strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	switch repl {
	case "0":
		if n, err := strconv.ParseInt(t, 0, 64); err == nil {
			return n == 0
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return f == 0
		}
		return false
	case `""`:
		s, err := strconv.Unquote(t)
		return err == nil && s == ""
	}
	return t == repl
}

// sampleIdx picks the mutants a --max-mutants cap keeps: an even deterministic
// sample (index i*n/cap for i in 0..cap-1). A cap of n or more, and a cap of
// zero or less, keep all in order.
func sampleIdx(n, cap int) []int {
	if cap <= 0 || n <= cap {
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

// ---- the pass ------------------------------------------------------------------

// lineMutTally is the outcome of the pass. Generated is before the cap;
// Tried is killed + killedByExisting + survived + notBuilt + inconclusive;
// unconfirmed counts the failures that did not repeat and so counted as
// survived; stopped says the time budget ended the pass early; notRechecked
// counts the survivors the budget left without their whole-package recheck.
type lineMutTally struct {
	generated, tried, killed, survived, notBuilt, inconclusive, unconfirmed int
	killedByExisting, notRechecked                                          int
	stopped                                                                 bool
	survivors                                                               []lineMutant
	byExisting                                                              []lineMutKill
}

// lineMutKill is a survivor of the diff-derived tests that pre-existing tests
// killed in the whole-package recheck; tests holds their sorted unit::name
// keys.
type lineMutKill struct {
	m     lineMutant
	tests []string
}

// lineMutants runs the line mutation pass. --max-mutants caps it separately from
// the single-unit rung and one --timeout bounds it: the pass stops starting
// mutants once that long has passed and keeps what it measured. A budget stop
// or a cancelled context returns the partial counts and nil — the verdict
// already decided is printed, never turned into ERROR. A variant that leaves
// the tree unclean is an ERROR like anywhere else.
func (r *runner) lineMutants(ctx context.Context, t *tree) error {
	if r.rc.opt.noLineMutants {
		r.lineMutantsNote("off: --no-line-mutants")
		return nil
	}
	ts := goTestTargets(r.headPassing())
	if len(ts) == 0 {
		r.lineMutantsNote("skipped: no diff-derived go test passed at head: the line operators edit Go source")
		r.lineMutantDynamicNote()
		return nil
	}
	// --timeout is only the outer budget: it never shortens a mutant's go
	// timer (a timeout shorter than the head-derived one would read a slow
	// but correct test as a kill). A budget that cannot hold one mutant run
	// skips the pass instead.
	if timer := r.lineMutRunTimeout(); timer+runGrace > r.rc.opt.timeout {
		r.lineMutantsNote(fmt.Sprintf("skipped, inconclusive: a mutant run needs --timeout >= %s (go timeout %s for a head run of %s, plus %s grace); --timeout is %s",
			timer+runGrace, timer, r.headRun.Round(time.Millisecond), runGrace, r.rc.opt.timeout))
		r.lineMutantDynamicNote()
		return nil
	}
	ms, unreadable := r.lineMutantSites(ctx)
	if len(ms) == 0 {
		r.lineMutantsNote("skipped: no mutation site on the changed Go production lines" + unreadableNote(unreadable))
		r.lineMutantDynamicNote()
		return nil
	}
	tally, err := r.runLineMutants(ctx, t, ts, ms)
	if err != nil {
		return err
	}
	r.rep.LineMutants = &lineMutantReport{Generated: tally.generated, Tried: tally.tried,
		Killed: tally.killed, KilledByExisting: tally.killedByExisting, Survived: tally.survived,
		NotBuilt: tally.notBuilt, Inconclusive: tally.inconclusive}
	r.lineMutantsNote(lineMutantsResult(tally, r.rc.opt.maxMutants, unreadable))
	r.lineMutantDynamicNote()
	open := map[string]bool{} // file:line of a mutant that still survives
	checkedDirs := map[string]bool{}
	for _, m := range tally.survivors {
		open[fmt.Sprintf("%s:%d", m.File, m.Line)] = true
		r.add("surviving_mutant", m.File, m.Line, "", fmt.Sprintf("%s: %s to %s", m.Op, m.From, m.To),
			"no diff-derived test fails when this line is changed this way")
		f := &r.rep.Findings[len(r.rep.Findings)-1]
		f.Review = true
		// Read the original blob. The working tree may still hold a variant.
		if !boundaryMutant(m) {
			continue
		}
		if src, ok := r.rc.bl.get(ctx, r.rc.head, m.File); ok {
			bc := r.buildContext(ctx, filepath.Dir(m.File))
			if bc == nil {
				continue
			}
			f.Equivalence, f.EquivalenceReason = classifyEquivalence(src, m, types.SizesFor(bc.Compiler, bc.GOARCH))
			if f.Equivalence == equivalenceProven {
				dir := filepath.Dir(m.File)
				if _, seen := checkedDirs[dir]; !seen {
					checkedDirs[dir] = t.predeclaredNamesIntact(ctx, dir)
				}
				if !checkedDirs[dir] {
					f.Equivalence, f.EquivalenceReason = "", ""
				}
			}
		}
	}
	r.duplicateNotes(tally.byExisting, open)
	return nil
}

// duplicateNotes adds one possibly_duplicate_test note per changed line
// whose every survivor of the diff-derived tests a pre-existing test killed
// (open holds the lines with a survivor left): the diff's new test adds
// nothing for that line. The note names every test that killed one of those
// mutants. The claim covers only the mutants the pass ran (--max-mutants
// samples) with a conclusive result: an inconclusive or unbuilt mutant of
// the line was never rechecked.
func (r *runner) duplicateNotes(kills []lineMutKill, open map[string]bool) {
	var lines []string
	byLine := map[string][]string{}
	first := map[string]lineMutant{}
	for _, k := range kills {
		at := fmt.Sprintf("%s:%d", k.m.File, k.m.Line)
		if open[at] {
			continue
		}
		if _, ok := first[at]; !ok {
			first[at] = k.m
			lines = append(lines, at)
		}
		for _, n := range k.tests {
			if !slices.Contains(byLine[at], n) {
				byLine[at] = append(byLine[at], n)
			}
		}
	}
	for _, at := range lines {
		// keys are unit::name; sort by the bare name (unit as tie-break) and
		// render bare, except a bare name two units share: both entries keep
		// their unit, or one name would stand for two different tests.
		keys := byLine[at]
		slices.SortFunc(keys, func(a, b string) int {
			ua, na := splitKey(a)
			ub, nb := splitKey(b)
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			return strings.Compare(ua, ub)
		})
		shared := map[string]int{}
		for _, k := range keys {
			_, n := splitKey(k)
			shared[n]++
		}
		names := make([]string, 0, len(keys))
		for _, k := range keys {
			_, n := splitKey(k)
			if shared[n] > 1 {
				names = append(names, k)
			} else {
				names = append(names, n)
			}
		}
		m, list := first[at], strings.Join(names, ", ")
		r.add("possibly_duplicate_test", m.File, m.Line, list,
			"the new test may duplicate "+list,
			"every sampled mutant of this line with a conclusive result that the diff-derived tests miss is killed by a pre-existing test: "+list)
		r.rep.Findings[len(r.rep.Findings)-1].Review = true
	}
}

// lineMutantsResult is the line_mutants tried note of a pass that ran.
func lineMutantsResult(tl lineMutTally, maxMutants, unreadable int) string {
	res := fmt.Sprintf("%d generated, %d run (cap --max-mutants %d), %d killed, %d killed by an existing test, %d survived, %d did not build, %d inconclusive",
		tl.generated, tl.tried, maxMutants, tl.killed, tl.killedByExisting, tl.survived, tl.notBuilt, tl.inconclusive)
	if tl.stopped {
		res += fmt.Sprintf(", stopped at the time budget after %d", tl.tried)
	}
	if tl.notRechecked > 0 {
		res += fmt.Sprintf(", %d survivors not rechecked at the time budget", tl.notRechecked)
	}
	if tl.unconfirmed > 0 {
		res += fmt.Sprintf(", %d failures that did not repeat counted as survived", tl.unconfirmed)
	}
	return res + unreadableNote(unreadable)
}

// unreadableNote is the tried-note suffix that counts the changed Go files
// lineMutantSites skipped as unreadable/unparsable; empty for none.
func unreadableNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", %d changed Go files skipped: unreadable/unparsable", n)
}

func (r *runner) lineMutantsNote(res string) {
	r.rep.Tried = append(r.rep.Tried, tried{Variant: "line_mutants", Result: res})
}

// lineMutantDynamicNote: TypeScript/Python/Rust production files in the diff
// have no ported line operators. A second entry names the count.
func (r *runner) lineMutantDynamicNote() {
	n := 0
	for _, p := range r.prod {
		if r.status[p] != 'A' && r.status[p] != 'M' {
			continue
		}
		if l := codeLang(p); l == "ts" || l == "py" || l == "rust" {
			n++
		}
	}
	if n > 0 {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "line_mutants_dynamic",
			Result: fmt.Sprintf("not run for %d TypeScript/Python/Rust production files: no line operators exist for them", n)})
	}
}

// goTestTargets keeps the go-adapter targets: the ported line operators edit
// Go source, so only go tests can kill a line mutant; a vitest/pytest target
// would run unchanged and vouch for nothing.
func goTestTargets(ts []*target) []*target {
	var out []*target
	for _, tg := range ts {
		if tg.ad.name() == "go" {
			out = append(out, tg)
		}
	}
	return out
}

// lineMutantSites: the mutants of every changed Go production file, in the
// diff's file order. A file whose diff cannot be read or whose head source
// does not parse has no trusted mutation site and is counted as unreadable
// for the tried note (coverage.go counts its diffFailures the same way).
func (r *runner) lineMutantSites(ctx context.Context) ([]lineMutant, int) {
	var out []lineMutant
	unreadable := 0
	for _, p := range r.prod {
		if r.status[p] != 'A' && r.status[p] != 'M' || codeLang(p) != "go" {
			continue
		}
		lines, err := r.changedLines(ctx, p)
		if err != nil {
			unreadable++
			continue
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
			unreadable++
			continue
		}
		for i := range ms {
			ms[i].File = p
		}
		out = append(out, ms...)
	}
	return out, unreadable
}

// runLineMutants runs the mutants against the head-passing go targets: one
// run per mutant, a confirmation run per candidate kill (classifyLineMutant),
// counted into the tally. The mutant runs carry their own timeout for the
// whole pass (set in the body); a budget stop or a cancellation keeps the
// partial counts.
func (r *runner) runLineMutants(ctx context.Context, t *tree, ts []*target, ms []lineMutant) (lineMutTally, error) {
	var tl lineMutTally
	tl.generated = len(ms)
	units, only := r.unitsOf(ts), keysOf(ts)
	// Every mutant run (and its #confirm run) gets its own go test -timeout,
	// scaled from the head run's measured wall time, not --timeout: a hung
	// mutant ends at go's own timeout — a kill — instead of burning the whole
	// budget (docs/limits.md). The process-group kill waits runGrace behind
	// it (isolate.go). revert: false: the mutant edits head's source only and
	// head's runner config is the one the diff-derived tests passed at head
	// with; the merge-base config is a revert variant's concern.
	// One absolute deadline for the whole pass: no test command of it, the
	// whole-package rechecks included, outlives start + --timeout
	// (procTimeout clamps each command's termination deadline to it).
	start := time.Now()
	// The second head run includes every target in only. Unrelated tests
	// in the whole package can take minutes and do not run here.
	r.rc.mutTimeout = r.lineMutRunTimeout()
	if r.selectedRun > 0 {
		r.rc.mutTimeout = scaledMutTimeout(r.selectedRun)
	}
	r.rc.passDeadline = start.Add(r.rc.opt.timeout)
	defer func() { r.rc.mutTimeout, r.rc.passDeadline = 0, time.Time{} }()
	for _, i := range sampleIdx(len(ms), r.rc.opt.maxMutants) {
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) >= r.rc.opt.timeout {
			tl.stopped = true
			break
		}
		m := ms[i]
		id := lineMutVariant(m)
		res, err := r.runVariant(ctx, t, variant{name: id, files: map[string][]byte{m.File: m.Content}, revert: false}, units, only)
		if err != nil {
			if ctx.Err() != nil {
				break // cancelled: keep the partial counts
			}
			return tl, err
		}
		tl.tried++
		kind, unconfirmed, err := r.classifyLineMutant(ctx, t, id, m, ts, res)
		if err != nil {
			return tl, err
		}
		tl.unconfirmed += unconfirmed
		switch kind {
		case lineMutKilled:
			tl.killed++
		case lineMutNotBuilt:
			tl.notBuilt++
		case lineMutInconclusive:
			tl.inconclusive++
		default:
			tl.survivors = append(tl.survivors, m)
		}
	}
	r.rc.mutTimeout = r.lineMutRunTimeout()
	err := r.recheckSurvivors(ctx, t, ts, start, &tl)
	tl.survived = len(tl.survivors)
	return tl, err
}

// recheckSurvivors reruns each survivor of the diff-derived tests once with
// the package's full test set: the whole units of those tests plus the
// mutant's own package (fullUnits), inside the pass's deadline. A
// pre-existing test kills the mutant only when it is no target of the run,
// existed at the merge base (a top-level test function of that name in the
// package's base _test.go files), passed in one whole-unit run of unmutated
// head (made lazily, once per pass, over every survivor's units), fails in
// the mutant's #full run and fails again in its #full-confirm run, which
// repeats the same selection. Such a mutant leaves tl.survivors for
// tl.byExisting. A run that hit a deadline is no evidence: the mutant stays a
// survivor, counted in tl.notRechecked when the pass budget is spent.
// Survivors the budget reaches first — including when the lazy head
// baseline itself spends the remaining budget — stay survivors and count in
// tl.notRechecked; survivors kept because no pre-existing test passed at
// head stay survivors but do not count there. A cancelled context keeps
// them as survivors and returns nil.
func (r *runner) recheckSurvivors(ctx context.Context, t *tree, ts []*target, start time.Time, tl *lineMutTally) error {
	if len(tl.survivors) == 0 {
		return nil
	}
	inBudget := func() bool { return time.Since(start) < r.rc.opt.timeout }
	var eligible map[string]bool // nil until the head run
	var still []lineMutant
	for i, m := range tl.survivors {
		if ctx.Err() != nil {
			still = append(still, tl.survivors[i:]...)
			break
		}
		if !inBudget() {
			tl.notRechecked += len(tl.survivors) - i
			still = append(still, tl.survivors[i:]...)
			break
		}
		if eligible == nil {
			headUnits := r.unitsOf(ts)
			for _, sm := range tl.survivors[i:] {
				for a, us := range r.fullUnits(ctx, ts, sm) {
					headUnits[a] = append(headUnits[a], us...) // runVariant dedupes
				}
			}
			head, err := r.runVariant(ctx, t, variant{name: "line_mutants head#full"}, headUnits, nil)
			if err != nil {
				if ctx.Err() != nil {
					still = append(still, tl.survivors[i:]...)
					break
				}
				return err
			}
			eligible = r.existingPassing(ctx, head)
			if !inBudget() {
				tl.notRechecked += len(tl.survivors) - i
				still = append(still, tl.survivors[i:]...)
				break
			}
			if len(eligible) == 0 {
				// no pre-existing test passed at head: none can kill
				still = append(still, tl.survivors[i:]...)
				break
			}
		}
		tests, checked, err := r.fullKill(ctx, t, m, r.fullUnits(ctx, ts, m), eligible, inBudget)
		if err != nil {
			if ctx.Err() != nil {
				still = append(still, tl.survivors[i:]...)
				break
			}
			return err
		}
		switch {
		case len(tests) > 0:
			tl.killedByExisting++
			tl.byExisting = append(tl.byExisting, lineMutKill{m: m, tests: tests})
		case !checked:
			tl.notRechecked++
			still = append(still, m)
		default:
			still = append(still, m)
		}
	}
	tl.survivors = still
	return nil
}

// fullUnits: the units of a survivor's whole-package recheck, the units of
// the diff-derived tests plus the mutant's own package when it has Go tests
// at head (a PR may add its test to another package only).
func (r *runner) fullUnits(ctx context.Context, ts []*target, m lineMutant) map[adapter][]string {
	units := r.unitsOf(ts)
	dir := filepath.Dir(m.File)
	for a := range units {
		if a.name() == "go" && !slices.Contains(units[a], dir) && len(a.scope(ctx, r.rc, dir)) > 0 {
			units[a] = append(units[a], dir)
		}
	}
	return units
}

// existingPassing: the keys of a whole-unit head run that passed, belong to
// no target of the run (a diff-derived test, passing at head or not) and
// name a test that existed at the merge base: a test the PR added that the
// diff parse did not identify (a seeded fuzz target) is no pre-existing test.
func (r *runner) existingPassing(ctx context.Context, head runResult) map[string]bool {
	isTarget := map[string]bool{}
	for _, tg := range r.targets {
		isTarget[tg.key] = true
	}
	atBase := map[string]map[string]bool{} // unit -> top-level test funcs at base
	out := map[string]bool{}
	for k, tr := range head.Tests {
		if tr.O != oPass || isTarget[k] {
			continue
		}
		u, name := splitKey(k)
		if _, ok := atBase[u]; !ok {
			atBase[u] = r.baseTestFuncs(ctx, u)
		}
		if atBase[u][strings.SplitN(name, "/", 2)[0]] {
			out[k] = true
		}
	}
	return out
}

func (r *runner) fileContext(ctx context.Context, unit, ref string) *build.Context {
	c := r.buildContext(ctx, unit)
	if c == nil {
		return nil
	}
	ctxt := *c // copy: the cached context is shared, OpenFile is per call
	ctxt.OpenFile = func(path string) (io.ReadCloser, error) {
		b, ok := r.rc.bl.get(ctx, ref, path)
		if !ok {
			return nil, os.ErrNotExist
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	return &ctxt
}

// baseTestFuncs: the top-level function names of the merge-base _test.go
// files of a Go package dir that build under this run's build context
// (GOOS/GOARCH/cgo and build tags, as `go list` reports them for the
// run's flags and environment: see buildContext). A file that does not
// build here, or does not parse, names nothing. A failed context query
// leaves the unit's tests ineligible for existing-test credit.
func (r *runner) baseTestFuncs(ctx context.Context, unit string) map[string]bool {
	out := map[string]bool{}
	ctxt := r.fileContext(ctx, unit, r.rc.mb)
	if ctxt == nil {
		return out
	}
	for _, f := range r.rc.bl.list(ctx, r.rc.mb, unit) {
		if !strings.HasSuffix(f, "_test.go") || filepath.Dir(f) != unit {
			continue
		}
		src, ok := r.rc.bl.get(ctx, r.rc.mb, f)
		if !ok {
			continue
		}
		matched, err := ctxt.MatchFile(filepath.Dir(f), filepath.Base(f))
		if err != nil || !matched {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, src, parser.SkipObjectResolution)
		if err != nil || af.Name.Name == "documentation" {
			continue
		}
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				out[fd.Name.Name] = true
			}
		}
	}
	return out
}

// fullKill runs mutant m over the whole units (#full) and, when an eligible
// test failed there, once more over the same selection (#full-confirm).
// tests are the names of the eligible tests that failed in both runs
// (judgeFull); checked is false when the pass budget ran out first.
func (r *runner) fullKill(ctx context.Context, t *tree, m lineMutant, units map[adapter][]string, eligible map[string]bool, inBudget func() bool) (tests []string, checked bool, err error) {
	v := variant{name: lineMutVariant(m) + "#full", files: map[string][]byte{m.File: m.Content}}
	full, err := r.runVariant(ctx, t, v, units, nil)
	if err != nil {
		return nil, true, err
	}
	if full.Deadline || len(fullCandidates(eligible, full)) == 0 {
		return judgeFull(eligible, full, runResult{}, inBudget())
	}
	if !inBudget() {
		return nil, false, nil
	}
	again, err := r.runVariant(ctx, t, variant{name: lineMutVariant(m) + "#full-confirm", files: v.files}, units, nil)
	if err != nil {
		return nil, true, err
	}
	return judgeFull(eligible, full, again, inBudget())
}

// fullCandidates: the eligible keys that failed in a #full run.
func fullCandidates(eligible map[string]bool, full runResult) []string {
	var out []string
	for k, tr := range full.Tests {
		if eligible[k] && tr.O == oFail {
			out = append(out, k)
		}
	}
	return out
}

// judgeFull decides a survivor's recheck from its #full run and its
// #full-confirm run over the same selection: the killers are the eligible
// keys that failed in both (their full unit::name keys, sorted: two units
// can hold a test of the same bare name). A run that hit a deadline is no
// evidence: no killer, and checked reports whether the pass budget was
// still open (false: the pass deadline cut it, an unfinished survivor).
func judgeFull(eligible map[string]bool, full, confirm runResult, budgetLeft bool) ([]string, bool, error) {
	if full.Deadline || confirm.Deadline {
		return nil, budgetLeft, nil
	}
	var names []string
	for _, k := range fullCandidates(eligible, full) {
		if confirm.Tests[k].O == oFail {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	return names, true, nil
}

type lineMutResult int

const (
	lineMutSurvived lineMutResult = iota
	lineMutKilled
	lineMutNotBuilt
	lineMutInconclusive
)

// lineMutTimeoutFactor scales the mutant run's go test -timeout from the
// head run's measured wall time, so a legitimately slow test still finishes
// under a mutant.
const lineMutTimeoutFactor = 4

// lineMutRunTimeout sizes the pass budget check and whole-package rechecks.
func (r *runner) lineMutRunTimeout() time.Duration {
	return scaledMutTimeout(r.headRun)
}

// scaledMutTimeout is one mutant run's go test -timeout:
// max(goTimeoutMin, lineMutTimeoutFactor x the head run's measured wall
// time), derived from the head run only, like the baseline-scaled timeouts
// of Stryker (timeoutFactor) and PIT (timeoutFactor + timeoutConstant).
// --timeout never caps it: lineMutants skips the pass when the run's
// termination deadline (procTimeout, this plus runGrace) does not fit in
// --timeout. docs/limits.md.
func scaledMutTimeout(head time.Duration) time.Duration {
	return max(goTimeoutMin, head*lineMutTimeoutFactor)
}

// lineMutKind is a target's outcome in a line mutant run: its own verdict,
// or a failure when go's own -timeout ended its package before it reported
// (a hang is a kill: the go timer is never shorter than the head-derived
// one), else its error or absence.
func (r *runner) lineMutKind(tg *target, res runResult) outcome {
	o := r.resultKind(tg, res)
	if (o == oError || o == oAbsent) && res.GoTimeout[tg.unit] {
		return oFail
	}
	return o
}

// classifyLineMutant classifies one mutant run through the shared
// candidate/confirm step (mutantRuns). Incomplete evidence is inconclusive,
// never killed, survived or not built: a run or confirmation that hit
// oxred's termination deadline (runResult.Deadline) or was cancelled, a
// target with no verdict that did not fail to compile (setup failure, no
// result), or a candidate whose confirmation gave no verdict. Otherwise a
// candidate whose confirmation fails again is a kill; a mutant whose every
// target failed to compile (runResult.BuildFail) is not built; else it
// survives, the second result counting its failures that did not repeat. A
// runner error other than a cancellation is an ERROR like anywhere else.
func (r *runner) classifyLineMutant(ctx context.Context, t *tree, id string, m lineMutant, ts []*target, res runResult) (lineMutResult, int, error) {
	again, cand, err := r.mutantRuns(ctx, t, variant{name: id, files: map[string][]byte{m.File: m.Content}, revert: false}, ts, res, r.lineMutKind)
	if err != nil && ctx.Err() == nil {
		return lineMutInconclusive, 0, err
	}
	kind, unconfirmed, err := r.judgeLineMutant(ts, res, cand, again, err != nil)
	if kind == lineMutKilled {
		for _, tg := range cand {
			tr := tg.tr
			// A package timeout counts in the tally, but only the test's
			// own failure in both runs can decide its verdict.
			if tr.Verdict == vInconclusive && tr.revertBuildGap && !tr.env &&
				r.resultKind(tg, res) == oFail && r.resultKind(tg, again) == oFail {
				tr.Verdict, tr.Variant = vRed, id
				tr.Reason = "fails twice on " + id
			}
		}
	}
	return kind, unconfirmed, err
}

// judgeLineMutant is classifyLineMutant's decision over a mutant run res, its
// candidates cand and their confirm run again (cancelled: the confirmation
// was interrupted).
func (r *runner) judgeLineMutant(ts []*target, res runResult, cand []*target, again runResult, cancelled bool) (lineMutResult, int, error) {
	if cancelled || res.Deadline || again.Deadline {
		return lineMutInconclusive, 0, nil
	}
	built := 0
	for _, tg := range ts {
		switch r.lineMutKind(tg, res) {
		case oPass, oSkip, oFail:
			built++
		default:
			if !res.BuildFail[tg.unit] {
				return lineMutInconclusive, 0, nil
			}
		}
	}
	if built == 0 {
		return lineMutNotBuilt, 0, nil
	}
	killed, incomplete := false, false
	for _, tg := range cand {
		switch r.lineMutKind(tg, again) {
		case oFail:
			killed = true
		case oPass, oSkip:
		default:
			incomplete = true
		}
	}
	switch {
	case killed:
		return lineMutKilled, 0, nil
	case incomplete:
		return lineMutInconclusive, 0, nil
	}
	return lineMutSurvived, len(cand), nil
}

const lineMutantPrefix = "line_mutant "

// lineMutVariant names the variant of one mutant run (the #confirm run of
// runVariant gets the same name with a #confirm suffix).
func lineMutVariant(m lineMutant) string {
	return fmt.Sprintf(lineMutantPrefix+"%s:%d:%d %s: %s to %s", m.File, m.Line, m.Column, m.Op, m.From, m.To)
}

// buildContext asks go itself for the build context of unit's module
// under this run's flags (goBuildFlags) and environment (rc.exec, the
// same environment go test runs in, GOFLAGS included), once per module
// root, cached on the runner. The result feeds build.Context.MatchFile
// in baseTestFuncs, so the file selection is go's own rather than a
// guess at how -tags splits --go-tags. A failed query (no go, a broken
// module) caches nil and disables existing-test credit for that module.
func (r *runner) buildContext(ctx context.Context, unit string) *build.Context {
	rc := r.rc
	if rc == nil || rc.opt == nil || rc.wt == "" || rc.iso == nil {
		return nil
	}
	root, _, err := goModule(rc.wt, unit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "oxred: cannot determine Go build context for %q: %v\n", unit, err)
		return nil
	}
	if r.buildCtxCache == nil {
		r.buildCtxCache = map[string]*build.Context{}
	}
	if c, ok := r.buildCtxCache[root]; ok {
		return c
	}
	c, err := r.queryBuildContext(ctx, root, unit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "oxred: cannot determine Go build context for %q: %v\n", unit, err)
	}
	r.buildCtxCache[root] = c
	return c
}

func (r *runner) queryBuildContext(ctx context.Context, root, unit string) (*build.Context, error) {
	pkgArg := "."
	if rel, _ := filepath.Rel(root, filepath.Join(r.rc.wt, unit)); rel != "." {
		pkgArg = "./" + filepath.ToSlash(rel)
	}
	// The tag lists are printed %q, not joined on ",": a legacy-form tag
	// can itself contain a comma ("other," from "other, integration"),
	// and a comma join would resurrect it as the tag "other".
	const format = "{{context.GOOS}}\n{{context.GOARCH}}\n{{context.CgoEnabled}}\n{{context.Compiler}}\n{{printf \"%q\" context.BuildTags}}\n{{printf \"%q\" context.ToolTags}}\n{{printf \"%q\" context.ReleaseTags}}"
	args := append([]string{"list", "-e"}, goBuildFlags(r.rc)...)
	args = append(args, "-json=false", "-f", format, pkgArg)
	pr, err := r.rc.exec(ctx, root, "go", args...)
	if err != nil {
		return nil, err
	}
	if pr.Exit != 0 {
		return nil, fmt.Errorf("go list exited with code %d: %s", pr.Exit, tail(string(pr.Stderr), 5))
	}
	lines := strings.Split(strings.TrimRight(string(pr.Stdout), "\n"), "\n")
	if len(lines) != 7 || lines[3] == "" {
		return nil, fmt.Errorf("unexpected go list build context output")
	}
	cgo, err := strconv.ParseBool(lines[2])
	if err != nil {
		return nil, fmt.Errorf("invalid go list cgo setting: %w", err)
	}
	buildTags, ok1 := parseQuotedList(lines[4])
	toolTags, ok2 := parseQuotedList(lines[5])
	releaseTags, ok3 := parseQuotedList(lines[6])
	if !ok1 || !ok2 || !ok3 {
		return nil, fmt.Errorf("invalid go list build context tags")
	}
	ctxt := build.Default
	ctxt.GOOS, ctxt.GOARCH, ctxt.CgoEnabled, ctxt.Compiler = lines[0], lines[1], cgo, lines[3]
	ctxt.BuildTags, ctxt.ToolTags, ctxt.ReleaseTags = buildTags, toolTags, releaseTags
	return &ctxt, nil
}

// parseQuotedList parses a %q-printed []string ("[]", or quoted elements
// separated by spaces), as go list prints context.BuildTags and kin.
func parseQuotedList(s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if s == "[]" {
		return nil, true
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	var out []string
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ")
		if s == "" {
			break
		}
		end := 1
		for end < len(s) {
			if s[end] == '\\' {
				end++
			} else if s[end] == '"' {
				break
			}
			end++
		}
		if end >= len(s) {
			return nil, false
		}
		v, err := strconv.Unquote(s[:end+1])
		if err != nil {
			return nil, false
		}
		out = append(out, v)
		s = s[end+1:]
	}
	return out, true
}
