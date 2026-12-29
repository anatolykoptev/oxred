// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type goAdapter struct{}

// goBuildFlags is the one definition of the build flags the Go runs:
// -tags <value> when --go-tags is set, else none. The go test runs and
// the go list build-context query (buildContext in linemutants.go) all
// take their flags from here, so GOFLAGS in the environment (carried by
// rc.exec's test env) is honoured by all of them the same way go honours
// it, and the --go-tags value is passed to go verbatim for go to split
// its own way.
func goBuildFlags(rc *runCtx) []string {
	if rc.opt != nil && rc.opt.goTags != "" {
		return []string{"-tags", rc.opt.goTags}
	}
	return nil
}

func (goAdapter) name() string         { return "go" }
func (goAdapter) owns(p string) bool   { return strings.HasSuffix(p, "_test.go") }
func (goAdapter) unit(p string) string { return filepath.Dir(p) }

var goTestName = regexp.MustCompile(`^Test([A-Z0-9_]|$)`)

// goTestLikeName: functions the go tool runs that the parse does not target.
var goTestLikeName = regexp.MustCompile(`^(Test|Fuzz|Example|Benchmark)([A-Z0-9_]|$)`)

func (goAdapter) parse(_ context.Context, _ *runCtx, path string, blob []byte) (parsed, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, blob, parser.ParseComments)
	if err != nil {
		return parsed{}, err
	}
	src := newSource(blob)
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	// ext is the rows of a node, through the one line table.
	ext := func(n ast.Node) (int, int) { return src.extent(off(n.Pos()), off(n.End())) }
	out := parsed{Helpers: map[string]string{}, RowStart: src.f.Lines()}
	if rows, ok := src.mask(append(goCommentRanges(fset, f, blob), goStringRanges(fset, f)...), opensGoMasked); ok {
		out.Code = rows
	}
	text := func(n ast.Node) string { return src.text(off(n.Pos()), off(n.End())) }
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			start, end := ext(d)
			if d.Recv == nil && goTestName.MatchString(d.Name.Name) && d.Name.Name != "TestMain" && isTestingT(d) {
				td := testDecl{Name: d.Name.Name, Start: start, End: end, Body: text(d)}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						td.Refs = append(td.Refs, id.Name)
					}
					return true
				})
				out.Tests = append(out.Tests, td)
				continue
			}
			out.Helpers[goDeclKey(d)] = hashText(text(d))
			if goTestLikeName.MatchString(d.Name.Name) {
				// a suite method or Fuzz/Example: not a helper extent, but named
				out.Opaque = append(out.Opaque, opaqueSpan{d.Name.Name, start, end, goOpaqueShape(d)})
				continue
			}
			out.Spans = append(out.Spans, declSpan{Name: d.Name.Name, Start: start, End: end})
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				names := specNames(s)
				for _, n := range names {
					out.Helpers[n] = hashText(text(s))
				}
				name := ""
				if len(names) > 0 {
					name = names[0]
				}
				start, end := ext(s)
				out.Spans = append(out.Spans, declSpan{Name: name, Start: start, End: end})
			}
		}
	}
	return out, nil
}

// goCommentRanges is the byte range of every comment. An end is read from the
// source bytes, never from c.End(): go/scanner drops carriage returns from the
// comment text, so for a comment in a file with CRLF line endings c.End() lies
// short of the real end. A line comment runs to the next line feed; a block
// comment to the first "*/" after its opener.
func goCommentRanges(fset *token.FileSet, f *ast.File, src []byte) [][2]int {
	var out [][2]int
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			off := fset.Position(c.Pos()).Offset
			end := len(src)
			if strings.HasPrefix(c.Text, "/*") {
				if i := bytes.Index(src[off+2:], []byte("*/")); i >= 0 {
					end = off + 2 + i + 2
				}
			} else if i := bytes.IndexByte(src[off:], '\n'); i >= 0 {
				end = off + i
			}
			out = append(out, [2]int{off, end})
		}
	}
	return out
}

// goStringRanges is the byte range of every string literal, interpreted
// and raw alike, quotes included.
func goStringRanges(fset *token.FileSet, f *ast.File) [][2]int {
	var out [][2]int
	ast.Inspect(f, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			out = append(out, [2]int{fset.Position(lit.Pos()).Offset, fset.Position(lit.End()).Offset})
		}
		return true
	})
	return out
}

// goOpaqueShape names why a test-like declaration is not a target.
func goOpaqueShape(d *ast.FuncDecl) string {
	n := d.Name.Name
	switch {
	case d.Recv != nil && goTestName.MatchString(n):
		return "a suite method (a method named Test..., run through a suite runner such as testify)"
	case d.Recv != nil:
		return "a method named " + n
	case n == "TestMain":
		return "TestMain"
	case goTestName.MatchString(n):
		return "a Test function without a *testing.T parameter"
	case strings.HasPrefix(n, "Fuzz"):
		return "a fuzz test (Fuzz...)"
	case strings.HasPrefix(n, "Example"):
		return "an example function (Example...)"
	}
	return "a benchmark (Benchmark...)"
}

func isTestingT(d *ast.FuncDecl) bool {
	ps := d.Type.Params.List
	if len(ps) != 1 {
		return false
	}
	st, ok := ps[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := st.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "T"
}

func specNames(s ast.Spec) []string {
	switch s := s.(type) {
	case *ast.ValueSpec:
		var ns []string
		for _, n := range s.Names {
			ns = append(ns, n.Name)
		}
		return ns
	case *ast.TypeSpec:
		return []string{s.Name.Name}
	}
	return nil
}

func (goAdapter) scope(ctx context.Context, rc *runCtx, unit string) []string {
	var out []string
	for _, f := range rc.bl.list(ctx, rc.head, unit) {
		if strings.HasSuffix(f, "_test.go") && filepath.Dir(f) == unit {
			out = append(out, f)
		}
	}
	return out
}

// goModule finds the module root (dir holding go.mod) for a package dir
// inside the worktree, and the module path.
func goModule(wt, pkgDir string) (root, modPath string, err error) {
	d := filepath.Join(wt, pkgDir)
	for {
		b, e := os.ReadFile(filepath.Join(d, "go.mod"))
		if e == nil {
			for _, ln := range strings.Split(string(b), "\n") {
				if f := strings.Fields(ln); len(f) == 2 && f[0] == "module" {
					return d, strings.Trim(f[1], `"`), nil
				}
			}
			return "", "", fmt.Errorf("no module line in %s/go.mod", d)
		}
		if d == wt || len(d) <= len(wt) {
			return "", "", fmt.Errorf("no go.mod above %s", pkgDir)
		}
		d = filepath.Dir(d)
	}
}

// importPath is the import path of dir, inside the module rooted at root
// with module path modPath.
func importPath(root, modPath, dir string) string {
	rel, _ := filepath.Rel(root, dir)
	if rel == "." {
		return modPath
	}
	return modPath + "/" + filepath.ToSlash(rel)
}

// repoDir maps a dir inside the module at root to its repo-relative path
// (the module root relative to wt, joined with the dir relative to root).
func repoDir(wt, root, dir string) string {
	modRel, _ := filepath.Rel(wt, root)
	pkgRel, _ := filepath.Rel(root, dir)
	return path.Join(filepath.ToSlash(modRel), filepath.ToSlash(pkgRel))
}

type goEvent struct {
	Action, Package, Test, Output, ImportPath, FailedBuild string
}

func (g goAdapter) run(ctx context.Context, rc *runCtx, units []string, only []string) (runResult, error) {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	wanted := map[string][]string{} // unit -> names
	for _, k := range only {
		u, n := splitKey(k)
		wanted[u] = append(wanted[u], n)
	}
	byMod := map[string][]string{}
	modPath := map[string]string{}
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			res.UnitErr[u] = "package dir absent in this variant"
			continue
		}
		root, mp, err := goModule(rc.wt, u)
		if err != nil {
			res.UnitErr[u] = err.Error()
			continue
		}
		byMod[root] = append(byMod[root], u)
		modPath[root] = mp
	}
	var cmds []string
	for root, us := range byMod {
		sort.Strings(us)
		args := []string{"test", "-json", "-count=1", "-vet=off", "-timeout", rc.goTimeout().String()}
		args = append(args, goBuildFlags(rc)...)
		if only != nil {
			names := map[string]bool{}
			for _, u := range us {
				for _, n := range wanted[u] {
					names[regexp.QuoteMeta(n)] = true
				}
			}
			if len(names) == 0 {
				continue
			}
			var ns []string
			for n := range names {
				ns = append(ns, n)
			}
			sort.Strings(ns)
			args = append(args, "-run", "^("+strings.Join(ns, "|")+")$")
		}
		ipToUnit := map[string]string{}
		for _, u := range us {
			ip := importPath(root, modPath[root], filepath.Join(rc.wt, u))
			pkgArg := "."
			rel, _ := filepath.Rel(root, filepath.Join(rc.wt, u))
			if rel != "." {
				pkgArg = "./" + filepath.ToSlash(rel)
			}
			ipToUnit[ip] = u
			args = append(args, pkgArg)
		}
		cmds = append(cmds, "go "+strings.Join(args, " "))
		pr, err := rc.execTest(ctx, root, false, "go", args...)
		if err != nil {
			return res, err
		}
		parseGoEvents(pr, ipToUnit, &res, rc.iso.run)
	}
	res.Cmd = strings.Join(cmds, " ; ")
	return res, nil
}

// goCoverPlan is what a coverage run needs besides the tests to run. All of
// it comes from the diff and the clone's go.mod files, never from a report.
type goCoverPlan struct {
	roots   []string            // module roots, sorted
	units   map[string][]string // module root -> its test packages, sorted
	modPath map[string]string
	pkgs    map[string][]string // module root -> import paths of its changed packages
	filter  coverFilter
}

// newGoCoverPlan plans the coverage of prod by the tests of units. A
// non-empty reason says why it cannot be measured.
func newGoCoverPlan(rc *runCtx, units []string, prod map[string][]int) (plan goCoverPlan, reason string) {
	byMod := map[string][]string{}
	modPath := map[string]string{}
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			continue // unit absent in this tree: nothing to cover there
		}
		root, mp, err := goModule(rc.wt, u)
		if err != nil {
			return plan, "coverage unavailable: no Go module for a test package"
		}
		byMod[root] = append(byMod[root], u)
		modPath[root] = mp
	}
	// import path of every changed production package -> repo-relative dir,
	// and the exact profile key of every changed production file.
	ipToRel := map[string]string{}
	expected := map[string]string{}
	for p := range prod {
		pkg := filepath.Dir(p)
		root, mp, err := goModule(rc.wt, pkg)
		if err != nil {
			return plan, "coverage unavailable: no Go module for a changed production file"
		}
		full := filepath.Join(rc.wt, pkg)
		ip := importPath(root, mp, full)
		ipToRel[ip] = repoDir(rc.wt, root, full)
		profileKey := ip + "/" + filepath.Base(p)
		if prev, exists := expected[profileKey]; exists && prev != p {
			return plan, "coverage unavailable: ambiguous Go package keys"
		}
		expected[profileKey] = p
	}
	plan = goCoverPlan{units: byMod, modPath: modPath, pkgs: map[string][]string{}, filter: coverFilter{keys: expected, lines: prod}}
	for root, us := range byMod {
		plan.roots = append(plan.roots, root)
		sort.Strings(us)
		for ip := range ipToRel {
			if ip == modPath[root] || strings.HasPrefix(ip, modPath[root]+"/") {
				plan.pkgs[root] = append(plan.pkgs[root], ip)
			}
		}
		sort.Strings(plan.pkgs[root])
	}
	sort.Strings(plan.roots)
	return plan, ""
}

// run executes the tests matching pattern in units us of the module at root
// with coverage on, and returns the command it ran. -coverpkg names the
// import paths of the packages of the changed Go production files, so the
// profile covers them even when the tests live in another package. The
// profile is a regular file under rc.iso.tmp (writable inside the sandbox,
// outside the clone): -coverprofile=/dev/fd/3 fails with "permission denied".
func (p goCoverPlan) run(ctx context.Context, rc *runCtx, root string, us []string, pattern, prof, overlay string, extra ...string) (procResult, string, error) {
	args := []string{"test"}
	if overlay != "" {
		args = append(args, "-overlay="+overlay)
	}
	args = append(args, extra...)
	args = append(args, "-covermode=set", "-count=1", "-vet=off", "-timeout", rc.goTimeout().String(),
		"-coverpkg="+strings.Join(p.pkgs[root], ","))
	args = append(args, goBuildFlags(rc)...)
	args = append(args, "-run", pattern, "-coverprofile="+prof)
	for _, u := range us {
		pkgArg := "."
		if rel, _ := filepath.Rel(root, filepath.Join(rc.wt, u)); rel != "." {
			pkgArg = "./" + filepath.ToSlash(rel)
		}
		args = append(args, pkgArg)
	}
	pr, err := rc.execTest(ctx, root, false, "go", args...)
	return pr, "go " + strings.Join(args, " "), err
}

// read parses the profile of a run. Its keys are matched only against the
// exact trusted import-path/file.go keys of the plan.
func (p goCoverPlan) read(ctx context.Context, rc *runCtx, prof string, startup bool) (map[string]map[int]bool, error) {
	return readAndParseReport(ctx, prof, rc.iso.tmp, func(pctx context.Context, data []byte) (map[string]map[int]bool, error) {
		return parseGoBlocks(pctx, data, p.filter, startup)
	})
}

// cover runs the head-passing tests of the units with coverage on, at head.
// An overlay adds the counters of test binaries the tests re-execute
// (gochildcover.go). Run each module just once, including when an
// instrumented test fails.
func (g goAdapter) cover(ctx context.Context, rc *runCtx, units, only []string, prod map[string][]int) (coverResult, error) {
	wanted := map[string][]string{} // unit -> names
	for _, k := range only {
		u, n := splitKey(k)
		wanted[u] = append(wanted[u], n)
	}
	plan, reason := newGoCoverPlan(rc, units, prod)
	if reason != "" {
		return coverResult{Reason: reason}, nil
	}
	var partial string
	var cmds []string
	cov := map[string]map[int]bool{}
	for i, root := range plan.roots {
		us := plan.units[root]
		if len(plan.pkgs[root]) == 0 {
			continue // no changed production package in this module
		}
		names := map[string]bool{}
		for _, u := range us {
			for _, n := range wanted[u] {
				names[regexp.QuoteMeta(n)] = true
			}
		}
		if len(names) == 0 {
			continue
		}
		var ns []string
		for n := range names {
			ns = append(ns, n)
		}
		sort.Strings(ns)
		prof := filepath.Join(rc.iso.tmp, fmt.Sprintf("oxred-cover-go-%d.out", i))
		dir, overlay, complete := goChildCoverOverlay(ctx, rc, us, wanted)
		if !complete {
			partial = "subprocess instrumentation unavailable for some Go test packages"
		}
		pr, cmd, err := plan.run(ctx, rc, root, us, "^("+strings.Join(ns, "|")+")$", prof, overlay)
		cmds = append(cmds, cmd)
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		if err != nil {
			return coverResult{Cmd: strings.Join(cmds, " ; ")}, err
		}
		if pr.Exit != 0 {
			return coverResult{Reason: fmt.Sprintf("go test failed under coverage (exit %d)", pr.Exit), Cmd: strings.Join(cmds, " ; ")}, nil
		}
		m, perr := plan.read(ctx, rc, prof, false)
		if perr != nil {
			if ctx.Err() != nil {
				return coverResult{Cmd: strings.Join(cmds, " ; ")}, ctx.Err()
			}
			return coverResult{Reason: perr.Error(), Cmd: strings.Join(cmds, " ; ")}, nil
		}
		mergeCoverLines(cov, m)
	}
	if len(cmds) == 0 {
		return coverResult{Reason: "no test unit of the targets shares a module with the changed production files"}, nil
	}
	return coverResult{Lines: cov, Reason: partial, Cmd: strings.Join(cmds, " ; ")}, nil
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

func relRunPaths(s, run string) string {
	if run == "" {
		return s
	}
	run = strings.TrimRight(filepath.Clean(run), `/\`)
	for _, sep := range []string{`\`, "/"} {
		needle := run + sep
		var out strings.Builder
		for {
			i := strings.Index(s, needle)
			if i < 0 {
				out.WriteString(s)
				break
			}
			if i == 0 || !isPathByte(s[i-1]) {
				out.WriteString(s[:i])
				s = s[i+len(needle):]
			} else {
				out.WriteString(s[:i+len(needle)])
				s = s[i+len(needle):]
			}
		}
		s = out.String()
	}
	return s
}

// isPathByte reports whether b can be part of a filesystem path. Anything
// else (space, tab, newline, ':', '(', '"', ”', '=', '[') marks the
// boundary where a new path may start.
func isPathByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	return strings.IndexByte(`/\._-~+`, b) >= 0
}

// goTimeoutOut is the text of go's testing alarm (the panic when a test
// binary reaches its -timeout).
const goTimeoutOut = "test timed out"

// goBuildFailedOut is the terminal frame of a go test package that did not
// compile; a package-load error ends on "[setup failed]" instead, though both
// carry FailedBuild.
const goBuildFailedOut = " [build failed]"

func parseGoEvents(pr procResult, ipToUnit map[string]string, res *runResult, runDir string) {
	out := map[string]*strings.Builder{}   // test key -> output
	build := map[string]*strings.Builder{} // import path -> build output
	pkgOut := map[string]*strings.Builder{}
	sawTest := map[string]bool{}
	pkgDone := map[string]bool{}
	timedOut := map[string]bool{}    // package -> go's testing alarm passed through
	buildFailed := map[string]bool{} // package -> its "[build failed]" frame passed through
	unitOf := func(ip string) string {
		ip = strings.SplitN(ip, " ", 2)[0]
		return ipToUnit[ip]
	}
	add := func(m map[string]*strings.Builder, k, s string) {
		if m[k] == nil {
			m[k] = &strings.Builder{}
		}
		if m[k].Len() < 64<<10 {
			m[k].WriteString(s)
		}
	}
	if pr.TimedOut {
		res.Deadline = true
	}
	sc := bufio.NewScanner(bytes.NewReader(pr.Stdout))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var e goEvent
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		if e.ImportPath != "" && (e.Action == "build-output" || e.Action == "build-fail") {
			add(build, e.ImportPath, e.Output)
			continue
		}
		u := unitOf(e.Package)
		if u == "" {
			continue
		}
		if strings.Contains(e.Output, goTimeoutOut) {
			timedOut[u] = true
		}
		if e.Test == "" && strings.HasSuffix(strings.TrimRight(e.Output, "\n"), goBuildFailedOut) {
			buildFailed[u] = true
		}
		top := strings.SplitN(e.Test, "/", 2)[0]
		switch {
		case e.Test != "" && e.Action == "output":
			add(out, key(u, top), e.Output)
		case e.Test == "" && e.Action == "output":
			add(pkgOut, u, e.Output)
		case e.Test != "" && strings.Contains(e.Test, "/"):
			// subtest verdicts roll up into the top-level test
		case e.Test != "" && (e.Action == "pass" || e.Action == "fail" || e.Action == "skip"):
			sawTest[u] = true
			o := map[string]outcome{"pass": oPass, "fail": oFail, "skip": oSkip}[e.Action]
			msg := ""
			if b := out[key(u, top)]; b != nil && o != oPass {
				msg = tail(b.String(), 30)
			}
			res.Tests[key(u, top)] = tres{O: o, Msg: msg}
		case e.Test == "" && (e.Action == "fail" || e.Action == "pass" || e.Action == "skip"):
			pkgDone[u] = true
			if e.Action == "fail" && e.FailedBuild != "" {
				msg := "build failed"
				if b := build[e.FailedBuild]; b != nil && b.Len() > 0 {
					msg += ":\n" + firstLines(relRunPaths(b.String(), runDir), 20)
				}
				res.UnitErr[u] = msg
			} else if e.Action == "fail" && !sawTest[u] {
				msg := "package failed before any test ran (TestMain/init/setup)"
				if b := pkgOut[u]; b != nil {
					msg += ": " + tail(b.String(), 20)
				}
				res.UnitErr[u] = msg
			}
			// Typed evidence for the line mutant pass only; UnitErr above is
			// what every other rung reads and stays as it was.
			if e.Action == "fail" && timedOut[u] {
				res.mark(&res.GoTimeout, u)
			}
			if e.Action == "fail" && e.FailedBuild != "" && buildFailed[u] {
				res.mark(&res.BuildFail, u)
			}
		}
	}
	for ip, u := range ipToUnit {
		if !pkgDone[u] && !sawTest[u] {
			if _, ok := res.UnitErr[u]; !ok {
				res.UnitErr[u] = fmt.Sprintf("no result for %s: %s", ip, tail(string(pr.Stderr), 20))
			}
		}
	}
}
