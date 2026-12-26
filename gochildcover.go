// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// goChildCoverInit is the body of the virtual test file of the coverage run.
// A test that re-executes its own binary hands the child GOCOVERDIR but not
// -test.gocoverdir, and a child that returns through testing then writes its
// counters to a temporary directory it deletes. The init makes GOCOVERDIR the
// child's default; the parent merges the counters of its own binary it finds
// there. A process given the flag, which includes every parent, is left
// untouched. Value.Set, not flag.Set: the flag must not look like one the
// command line set. The import aliases keep clear of package-level names.
const goChildCoverInit = `

import (
	oxredChildFlag "flag"
	oxredChildOS "os"
	oxredChildStrings "strings"
	oxredChildTesting "testing"
)

func init() {
	dir := oxredChildOS.Getenv("GOCOVERDIR")
	if dir == "" {
		return
	}
	for _, a := range oxredChildOS.Args {
		if oxredChildStrings.HasPrefix(a, "-test.gocoverdir") || oxredChildStrings.HasPrefix(a, "--test.gocoverdir") {
			return
		}
	}
	if st, err := oxredChildOS.Stat(dir); err != nil || !st.IsDir() {
		return
	}
	oxredChildTesting.Init()
	if f := oxredChildFlag.Lookup("test.gocoverdir"); f != nil && f.Value.String() == "" {
		_ = f.Value.Set(dir)
	}
}
`

// goChildCoverOverlay writes a go build overlay that adds one virtual test
// file to each unit, and returns the fresh directory under rc.iso.tmp that
// holds it (the caller removes it) and the overlay path. The checkout is not
// written. Both are "" when there is nothing to add or the overlay cannot be
// built. The last result records whether all selected units got an overlay.
func goChildCoverOverlay(ctx context.Context, rc *runCtx, units []string, wanted map[string][]string) (dir, overlay string, complete bool) {
	if rc.bl == nil {
		return "", "", false
	}
	for _, kv := range rc.iso.env {
		// -overlay on the command line would replace the one in GOFLAGS.
		if strings.HasPrefix(kv, "GOFLAGS=") && strings.Contains(kv, "-overlay") {
			return "", "", false
		}
	}
	scan := runner{rc: rc}
	pkgs := map[string]string{} // unit -> package clause of the virtual file
	for _, u := range units {
		if name := scan.goTestPackage(ctx, u, wanted[u]); name != "" {
			pkgs[u] = name
		}
	}
	if len(pkgs) == 0 {
		return "", "", false
	}
	dir, err := os.MkdirTemp(rc.iso.tmp, "oxredgochild")
	if err != nil {
		return "", "", false
	}
	// go matches overlay keys as strings, against whichever spelling of the
	// worktree path its working directory resolves to.
	roots := []string{rc.wt}
	if real, err := filepath.EvalSymlinks(rc.wt); err == nil && real != rc.wt {
		roots = append(roots, real)
	}
	// The files of a package initialise in name order: zz puts this one last.
	base := "zz_" + filepath.Base(dir) + "_test.go"
	replace := map[string]string{}
	for u, name := range pkgs {
		src := filepath.Join(dir, name+".go")
		if err := os.WriteFile(src, []byte("package "+name+goChildCoverInit), 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", "", false
		}
		for _, r := range roots {
			replace[filepath.Join(r, u, base)] = src
		}
	}
	b, err := json.Marshal(map[string]map[string]string{"Replace": replace})
	if err == nil {
		overlay = filepath.Join(dir, "overlay.json")
		err = os.WriteFile(overlay, b, 0o600)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", false
	}
	return dir, overlay, len(pkgs) == len(units)
}

// goTestPackage is the package clause of the first test file of unit at head
// that declares one of names: the package under test or its external _test
// package. Those tests passed, so that package is in the test binary under
// the current build constraints.
func (r *runner) goTestPackage(ctx context.Context, unit string, names []string) string {
	rc := r.rc
	ctxt := r.fileContext(ctx, unit, rc.head)
	if ctxt == nil {
		return ""
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, p := range (goAdapter{}).scope(ctx, rc, unit) {
		if ok, err := ctxt.MatchFile(filepath.Dir(p), filepath.Base(p)); err != nil || !ok {
			continue
		}
		src, ok := rc.bl.get(ctx, rc.head, p)
		if !ok {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && want[fd.Name.Name] {
				return f.Name.Name
			}
		}
	}
	return ""
}
