// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// The Rust adapter. Tests are found statically by a lexer of the file (no
// Rust toolchain at parse time): a Go walk over the bytes that skips // and
// nested /* */ comments, "strings" with escapes, raw strings r"..." /
// r#"..."# (any # count), char and byte literals and lifetimes ('a), and
// matches braces. A fn whose stacked attributes end in a test attribute
// (#[test], #[tokio::test], #[rstest], ...) is a test, addressed by its
// module path inside the file; every other fn, const, static, type, struct,
// enum, trait and macro is a helper with an extent and a hash, like Go's.
//
// Running needs the toolchain: each unit's Cargo package is discovered in
// the clone (the nearest Cargo.toml with a [package] section above the unit
// dir), parsed names are mapped to exact libtest ids with
// `cargo test -p <crate> <--lib|--test <target>> -- --list --format terse`
// (module nesting and integration tests in tests/ resolved there), and the
// filtered run selects only the targets those ids came from: `cargo test
// -p <crate> --lib [--test <target>] --no-fail-fast -- --exact <ids>`. Its per-test
// lines (ok / FAILED / ignored) become the verdicts.
type rustAdapter struct{}

func (rustAdapter) name() string       { return "rust" }
func (rustAdapter) owns(p string) bool { return strings.HasSuffix(p, ".rs") }

// unit is the path-only fallback (the file's dir). Runs address the Cargo
// package instead: unitAt finds the nearest ancestor Cargo.toml with a
// [package] section in the head or merge-base tree.
func (rustAdapter) unit(p string) string { return filepath.Dir(p) }

func (rustAdapter) unitAt(ctx context.Context, rc *runCtx, path string) string {
	fallback := filepath.Dir(path)
	for _, sha := range []string{rc.head, rc.mb} {
		dir := fallback
		for {
			manifest := filepath.ToSlash(filepath.Join(dir, "Cargo.toml"))
			if dir == "." {
				manifest = "Cargo.toml"
			}
			if src, ok := rc.bl.get(ctx, sha, manifest); ok && hasCargoPackage(string(src)) {
				return filepath.ToSlash(dir)
			}
			if dir == "." || dir == "/" {
				break
			}
			dir = filepath.Dir(dir)
		}
	}
	return filepath.ToSlash(fallback)
}

func (rustAdapter) parse(ctx context.Context, rc *runCtx, path string, blob []byte) (parsed, error) {
	src := newSource(blob)
	s := rustScan(blob)
	out := parsed{Helpers: map[string]string{}, RowStart: src.f.Lines()}
	if rows, ok := src.mask(s.comments, opensSlashComment); ok {
		out.Code = rows
	}
	modulePath := path
	if rc != nil {
		if unit := (rustAdapter{}).unitAt(ctx, rc, path); unit != "." {
			modulePath = strings.TrimPrefix(modulePath, unit+"/")
		}
	}
	prefix := rustModulePrefix(modulePath)
	for _, t := range s.tests {
		name := t.name
		if prefix != "" {
			name = prefix + "::" + name
		}
		start, end := src.extent(t.start, t.end)
		out.Tests = append(out.Tests, testDecl{Name: name, Start: start, End: end, Body: src.text(t.start, t.end), Refs: t.refs})
	}
	for _, it := range s.items {
		start, end := src.extent(it.start, it.end)
		out.Spans = append(out.Spans, declSpan{Name: it.name, Start: start, End: end, StartOff: it.start, EndOff: it.end})
		if it.hash {
			out.Helpers[it.key] = hashText(src.text(it.start, it.end))
		}
	}
	return out, nil
}

// rustModulePrefix derives the module path a standard-layout file adds to
// the tests lexed inside it. src/lib.rs, src/main.rs, src/bin/<name>.rs,
// tests/<name>.rs and tests/<name>/main.rs are target roots and add nothing;
// their module files add their path under that root (src/foo/bar.rs ->
// foo::bar, tests/it/util.rs -> util). Custom target paths are unknowable
// from the file name and are left unprefixed; --list suffix matching still
// resolves those.
func rustModulePrefix(path string) string {
	p := filepath.ToSlash(path)
	parts := strings.Split(p, "/")
	at := -1
	for i, part := range parts {
		// A tests/ directory under src/ is an ordinary module tree, not the
		// integration-target root: the source layout wins whenever it exists.
		if part == "src" {
			at = i
		}
	}
	if at < 0 {
		for i, part := range parts {
			if part == "tests" {
				at = i
			}
		}
	}
	if at < 0 || at+1 >= len(parts) {
		return ""
	}
	rel := append([]string{}, parts[at+1:]...)
	for i := range rel {
		rel[i] = strings.TrimSuffix(rel[i], ".rs")
	}
	clean := func(parts []string) []string {
		if len(parts) == 0 {
			return nil
		}
		switch parts[len(parts)-1] {
		case "lib", "main", "mod":
			parts = parts[:len(parts)-1]
		}
		return parts
	}
	if parts[at] == "tests" {
		if len(rel) == 1 {
			return ""
		}
		// tests/common/mod.rs is the module common itself (the usual shared
		// support layout); only a file below a target directory drops that
		// directory (tests/it/util.rs inside tests/it/main.rs).
		if len(rel) == 2 && rel[1] == "mod" {
			return rel[0]
		}
		return strings.Join(clean(rel[1:]), "::")
	}
	if rel[0] == "bin" {
		if len(rel) == 2 {
			return ""
		}
		return strings.Join(clean(rel[2:]), "::")
	}
	return strings.Join(clean(rel), "::")
}

// scope lists the unit's Rust files that declare tests at head, recursively:
// a helper changed in a parent module is used by the tests of its submodules
// too (Go's scope is the one package dir; Rust modules nest). Rust unit tests
// commonly sit in an inline #[cfg(test)] module of a production file, so the
// classifier's test-file set is not enough here.
func (rustAdapter) scope(_ context.Context, rc *runCtx, unit string) []string {
	var out []string
	for _, f := range rustUnitFiles(rc, unit) {
		out = append(out, f.rel)
	}
	return out
}

// ---- the lexer -----------------------------------------------------------------

type rustTest struct {
	name       string // module path inside the file, joined with "::"
	start, end int    // byte offsets: first attribute (or the fn keyword) to the body's last byte
	refs       []string
}

type rustItem struct {
	name       string
	key        string // helper-map key (the name)
	kind       string // fn, mod, struct, enum, ...
	start, end int
	bodyStart  int  // fn only: one byte past the opening brace; 0 without a body
	bodyEnd    int  // fn only: the closing brace offset
	hash       bool // a helper whose text is hashed (fn, const, static, type, struct, enum, trait, macro)
}

type rustScanOut struct {
	comments   [][2]int
	tests      []rustTest
	items      []rustItem
	testRanges [][2]int // byte extents of inline #[cfg(test)] module bodies
}

type rustFrame struct {
	mod     bool
	cfgTest bool
	start   int
}

// rustTestAttr: the last segment of an attribute path that marks its fn a
// test. #[test], #[tokio::test], #[async_std::test] and #[rstest] (with or
// without arguments) match; #[should_panic], #[cfg], #[bench] do not.
func rustTestAttr(seg string) bool { return seg == "test" || seg == "rstest" }

var rustHashedItem = map[string]bool{"const": true, "static": true, "type": true, "struct": true, "enum": true, "trait": true, "macro_rules": true, "macro": true}

type rustLexer struct {
	b          []byte
	i          int
	comments   [][2]int
	tests      []rustTest
	items      []rustItem
	testRanges [][2]int
	mods       []string    // module name stack (inline mod bodies)
	frames     []rustFrame // brace frames: a mod body pops its name at "}"
	pending    bool        // a test attribute waits for its fn
	attrAt     int         // offset of the first attribute of the pending run
	cfgPending bool        // a cfg(test) attribute waits for its item
	cfgAttrAt  int         // offset of the first cfg(test) attribute of the run
}

func rustScan(src []byte) rustScanOut {
	lx := &rustLexer{b: src}
	lx.run()
	return rustScanOut{comments: lx.comments, tests: lx.tests, items: lx.items, testRanges: lx.testRanges}
}

func (lx *rustLexer) run() {
	for lx.i < len(lx.b) {
		if lx.skipUnit() {
			continue
		}
		c := lx.b[lx.i]
		switch {
		case isRustIdentStart(c):
			lx.ident()
		case c == '#':
			lx.attribute()
		case c == '{':
			lx.frames = append(lx.frames, rustFrame{})
			lx.i++
		case c == '}':
			if n := len(lx.frames); n > 0 {
				f := lx.frames[n-1]
				lx.frames = lx.frames[:n-1]
				if f.mod && len(lx.mods) > 0 {
					lx.mods = lx.mods[:len(lx.mods)-1]
				}
				if f.cfgTest {
					lx.testRanges = append(lx.testRanges, [2]int{f.start, lx.i + 1})
				}
			}
			lx.i++
		case c == ';' || c == ',' || c == ':':
			lx.pending = false // an attribute run cannot bridge these
			lx.cfgPending = false
			lx.i++
		default:
			lx.i++
		}
	}
}

func isRustIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
func isRustIdentCont(c byte) bool { return isRustIdentStart(c) || (c >= '0' && c <= '9') }

func (lx *rustLexer) scanIdent() string {
	s := lx.i
	for lx.i < len(lx.b) && isRustIdentCont(lx.b[lx.i]) {
		lx.i++
	}
	return string(lx.b[s:lx.i])
}

// skipUnit skips one comment, string, raw string, char/byte literal or
// lifetime at lx.i and reports whether it did. Comments are recorded for
// the mask; everything else is only passed over.
func (lx *rustLexer) skipUnit() bool {
	if lx.i >= len(lx.b) {
		return false
	}
	c := lx.b[lx.i]
	switch {
	case c == '/' && lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '/':
		lx.lineComment()
		return true
	case c == '/' && lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '*':
		lx.blockComment()
		return true
	case c == '"':
		lx.skipString()
		return true
	case c == '\'':
		lx.skipCharOrLifetime()
		return true
	case isRustIdentStart(c):
		j := lx.i
		id := lx.scanIdent()
		if (id == "r" || id == "br") && isRawDelim(lx.b, lx.i) {
			lx.skipRawString()
			return true
		}
		if id == "b" && lx.i < len(lx.b) {
			switch {
			case lx.b[lx.i] == '"':
				lx.skipString()
			case lx.b[lx.i] == '\'':
				lx.skipCharOrLifetime()
			case lx.b[lx.i] == 'r' && isRawDelim(lx.b, lx.i+1):
				lx.i++
				lx.skipRawString()
			default:
				lx.i = j // a plain identifier, not a literal prefix
				return false
			}
			return true
		}
		lx.i = j // a plain identifier, not a literal prefix
		return false
	}
	return false
}

// isRawDelim reports whether a raw-string delimiter (a run of #s closed by a
// quote) starts at i. A raw identifier (r#type) is a # run followed by an
// identifier, not by a quote, and is not one.
func isRawDelim(b []byte, i int) bool {
	j := i
	for j < len(b) && b[j] == '#' {
		j++
	}
	return j < len(b) && b[j] == '"'
}

func (lx *rustLexer) lineComment() {
	start := lx.i
	for lx.i < len(lx.b) && lx.b[lx.i] != '\n' {
		lx.i++
	}
	lx.comments = append(lx.comments, [2]int{start, lx.i})
}

// blockComment: Rust block comments nest; the range ends at the comment's
// own closing delimiter.
func (lx *rustLexer) blockComment() {
	start := lx.i
	depth := 0
	for lx.i < len(lx.b) {
		if lx.b[lx.i] == '/' && lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '*' {
			depth++
			lx.i += 2
			continue
		}
		if lx.b[lx.i] == '*' && lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '/' {
			depth--
			lx.i += 2
			if depth == 0 {
				break
			}
			continue
		}
		lx.i++
	}
	lx.comments = append(lx.comments, [2]int{start, lx.i})
}

func (lx *rustLexer) skipString() {
	lx.i++ // past the opening quote
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if c == '\\' {
			lx.i += 2 // an escape, including the string-continuation \ + newline
			continue
		}
		lx.i++
		if c == '"' {
			return
		}
	}
}

// skipRawString: lx.i is at the first # of the closing delimiter run (the
// opening r#" was consumed by the caller); it ends at the " followed by the
// same # count.
func (lx *rustLexer) skipRawString() {
	n := 0
	for lx.i < len(lx.b) && lx.b[lx.i] == '#' {
		n++
		lx.i++
	}
	lx.i++ // past the opening "
	for lx.i < len(lx.b) {
		if lx.b[lx.i] == '"' {
			ok := true
			for k := 0; k < n; k++ {
				if lx.i+1+k >= len(lx.b) || lx.b[lx.i+1+k] != '#' {
					ok = false
					break
				}
			}
			if ok {
				lx.i += n + 1
				return
			}
		}
		lx.i++
	}
}

// skipCharOrLifetime passes over a lifetime ('a, 'static: quote plus
// identifier, no closing quote) and a char or byte literal ('x', '\n',
// '\u{...}', one non-ASCII character: the content is one character and a
// closing quote follows, whatever it is).
func (lx *rustLexer) skipCharOrLifetime() {
	lx.i++ // past the opening quote
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if c == '\\' {
			lx.i++
			lx.skipCharEscape()
			continue
		}
		if c == '\'' {
			lx.i++
			return
		}
		if isRustIdentCont(c) {
			lx.i++
			continue
		}
		// One more character of a literal: '{', '}', a non-ASCII character.
		lx.i += utf8Len(c)
		if lx.i < len(lx.b) && lx.b[lx.i] == '\'' {
			lx.i++
		}
		return
	}
}

// skipCharEscape passes over one escape sequence of a char literal, the
// backslash consumed: \n, \\, \', \u{...}, \x{...}.
func (lx *rustLexer) skipCharEscape() {
	if lx.i >= len(lx.b) {
		return
	}
	e := lx.b[lx.i]
	lx.i++
	if (e == 'u' || e == 'x') && lx.i < len(lx.b) && lx.b[lx.i] == '{' {
		for lx.i < len(lx.b) && lx.b[lx.i] != '}' {
			lx.i++
		}
		if lx.i < len(lx.b) {
			lx.i++
		}
	}
}

// utf8Len is the width of the UTF-8 sequence starting with c.
func utf8Len(c byte) int {
	switch {
	case c >= 0xF0:
		return 4
	case c >= 0xE0:
		return 3
	case c >= 0xC0:
		return 2
	}
	return 1
}

// attribute: #[...] (outer: a test marker arms the next fn) and #![...]
// (inner: never a marker).
func (lx *rustLexer) attribute() {
	start := lx.i
	outer := lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '[' && !(lx.i+2 < len(lx.b) && lx.b[lx.i+2] == '!')
	inner := lx.i+1 < len(lx.b) && lx.b[lx.i+1] == '!' && lx.i+2 < len(lx.b) && lx.b[lx.i+2] == '['
	if !outer && !inner {
		lx.i++
		return
	}
	lx.i += 2
	marker := false
	if outer {
		marker = lx.attrPath()
	}
	lx.skipAttrRest()
	if marker {
		if !lx.pending {
			lx.attrAt = start
		}
		lx.pending = true
	}
	if outer && rustCfgTestAttr(string(lx.b[start:lx.i])) {
		if !lx.cfgPending {
			lx.cfgAttrAt = start
		}
		lx.cfgPending = true
	}
	// A non-marker attribute does not clear the run: #[test], #[cfg(test)]
	// and #[should_panic] stack.
}

var rustCfgTestRe = regexp.MustCompile(`^#\[\s*cfg\s*\(\s*test\s*\)\s*\]$`)

// rustCfgTestAttr: exactly #[cfg(test)] (whitespace aside). cfg(any(test, ...))
// is not test-only: the feature side of it compiles into production code.
func rustCfgTestAttr(attr string) bool { return rustCfgTestRe.MatchString(attr) }

// attrPath reads the attribute's path (idents separated by "::") and reports
// whether its last segment marks a test.
func (lx *rustLexer) attrPath() bool {
	marker := false
	for {
		lx.skipSpaceComments()
		if lx.i >= len(lx.b) || !isRustIdentStart(lx.b[lx.i]) {
			return marker
		}
		marker = rustTestAttr(lx.scanIdent())
		lx.skipSpaceComments()
		if lx.i+1 < len(lx.b) && lx.b[lx.i] == ':' && lx.b[lx.i+1] == ':' {
			lx.i += 2
			continue
		}
		return marker
	}
}

// skipAttrRest scans to the attribute's closing ] over its arguments (a
// paren/bracket depth, with strings, raw strings and comments inside).
func (lx *rustLexer) skipAttrRest() {
	depth := 0
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if lx.skipUnit() {
			continue
		}
		switch c {
		case '(', '[':
			depth++
			lx.i++
		case ')':
			if depth > 0 {
				depth--
			}
			lx.i++
		case ']':
			if depth == 0 {
				lx.i++
				return
			}
			depth--
			lx.i++
		default:
			lx.i++
		}
	}
}

func (lx *rustLexer) ident() {
	kwStart := lx.i
	id := lx.scanIdent()
	switch id {
	case "fn":
		lx.funcDecl(kwStart)
		return
	case "mod":
		lx.modDecl()
		return
	case "struct", "enum", "union", "trait", "impl", "use", "macro_rules", "macro":
		lx.itemDecl(id)
		return
	case "const", "static", "type":
		// "const fn" is a function modifier, not a const item.
		if lx.peekWord() != "fn" {
			lx.itemDecl(id)
		}
		return
	}
	// Modifiers (pub, async, unsafe, extern, default) and plain identifiers:
	// nothing to consume; the main loop continues at the next token.
}

// peekWord reads the next identifier past whitespace (no comments: a
// comment there is rare and the main loop records it) without moving lx.i.
func (lx *rustLexer) peekWord() string {
	j := lx.i
	for j < len(lx.b) && (lx.b[j] == ' ' || lx.b[j] == '\t' || lx.b[j] == '\n' || lx.b[j] == '\r') {
		j++
	}
	if j >= len(lx.b) || !isRustIdentStart(lx.b[j]) {
		return ""
	}
	s := j
	for j < len(lx.b) && isRustIdentCont(lx.b[j]) {
		j++
	}
	return string(lx.b[s:j])
}

// skipSpaceComments advances lx.i past whitespace and comments; the
// comments are recorded for the mask.
func (lx *rustLexer) skipSpaceComments() {
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			lx.i++
			continue
		}
		if c == '/' && lx.i+1 < len(lx.b) && (lx.b[lx.i+1] == '/' || lx.b[lx.i+1] == '*') {
			lx.skipUnit()
			continue
		}
		return
	}
}

func (lx *rustLexer) funcDecl(kwStart int) {
	lx.skipSpaceComments()
	name := ""
	if lx.i < len(lx.b) && isRustIdentStart(lx.b[lx.i]) {
		name = lx.scanIdent()
	}
	// The signature runs to the body's { or, for a declaration without a
	// body (a trait method), to the ; — over parens, brackets, strings,
	// literals and comments, ignoring generics entirely.
	depth := 0
	end := len(lx.b)
	var refs []string
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if lx.skipUnit() {
			continue
		}
		switch c {
		case '(', '[':
			depth++
			lx.i++
		case ')', ']':
			if depth > 0 {
				depth--
			}
			lx.i++
		case '{':
			if depth > 0 {
				lx.i++
				continue
			}
			lx.i++ // past the opening brace: scanFnBody starts inside the body
			bodyStart := lx.i
			end = lx.scanFnBody(&refs)
			lx.finishFn(kwStart, name, end, refs, bodyStart, end-1)
			return
		case ';':
			if depth == 0 {
				end = lx.i + 1
				lx.i = end
				lx.finishFn(kwStart, name, end, nil, 0, 0)
				return
			}
			lx.i++
		default:
			lx.i++
		}
	}
	lx.finishFn(kwStart, name, end, refs, 0, 0)
}

// scanFnBody walks a fn body from its opening { (lx.i is past it) to the
// matching }, collecting the identifiers of the body while a test attribute
// is pending, and returns the offset past the closing }.
func (lx *rustLexer) scanFnBody(refs *[]string) int {
	depth := 1
	for lx.i < len(lx.b) && depth > 0 {
		c := lx.b[lx.i]
		if lx.skipUnit() {
			continue
		}
		if isRustIdentStart(c) {
			if lx.pending {
				*refs = append(*refs, lx.scanIdent())
			} else {
				lx.scanIdent()
			}
			continue
		}
		switch c {
		case '{':
			depth++
			lx.i++
		case '}':
			depth--
			lx.i++
		default:
			lx.i++
		}
	}
	return lx.i
}

func (lx *rustLexer) finishFn(kwStart int, name string, end int, refs []string, bodyStart, bodyEnd int) {
	if name == "" {
		lx.pending = false
		lx.attrAt = 0
		return
	}
	if lx.pending {
		tname := name
		if len(lx.mods) > 0 {
			tname = strings.Join(lx.mods, "::") + "::" + name
		}
		// The extent starts on the run's first attribute line; the fn keyword
		// is the fallback when no attribute offset was recorded.
		start := lx.attrAt
		if start == 0 || start > kwStart {
			start = kwStart
		}
		lx.tests = append(lx.tests, rustTest{name: tname, start: start, end: end, refs: refs})
	} else {
		lx.items = append(lx.items, rustItem{name: name, key: name, kind: "fn", start: kwStart, end: end, bodyStart: bodyStart, bodyEnd: bodyEnd, hash: true})
	}
	lx.pending = false
	lx.attrAt = 0
	lx.cfgPending = false
	lx.cfgAttrAt = 0
}

func (lx *rustLexer) modDecl() {
	kwStart := lx.i
	lx.skipSpaceComments()
	name := ""
	if lx.i < len(lx.b) && isRustIdentStart(lx.b[lx.i]) {
		name = lx.scanIdent()
	}
	lx.skipSpaceComments()
	end := lx.i
	if lx.i < len(lx.b) && lx.b[lx.i] == '{' {
		// An inline module body: the main loop walks it, the frame pops the
		// name at its closing brace. A "mod name;" file module is parsed
		// separately when that file itself changes.
		start := kwStart
		if lx.cfgPending && lx.cfgAttrAt < start {
			start = lx.cfgAttrAt
		}
		lx.mods = append(lx.mods, name)
		lx.frames = append(lx.frames, rustFrame{mod: true, cfgTest: lx.cfgPending, start: start})
		lx.i++
		end = lx.i
	} else if lx.i < len(lx.b) && lx.b[lx.i] == ';' {
		end = lx.i + 1
		lx.i = end
	}
	lx.items = append(lx.items, rustItem{name: name, key: name, kind: "mod", start: kwStart, end: end, hash: false})
	lx.pending = false
	lx.attrAt = 0
	lx.cfgPending = false
	lx.cfgAttrAt = 0
}

func (lx *rustLexer) itemDecl(kw string) {
	start := lx.i
	name := lx.itemName(kw)
	end, resume := lx.scanItemEnd()
	lx.items = append(lx.items, rustItem{name: name, key: name, kind: kw, start: start, end: end, hash: rustHashedItem[kw]})
	lx.i = resume
	lx.pending = false
	lx.attrAt = 0
	lx.cfgPending = false
	lx.cfgAttrAt = 0
}

func (lx *rustLexer) itemName(kw string) string {
	if kw == "macro_rules" || kw == "macro" {
		lx.skipSpaceComments()
		if lx.i < len(lx.b) && lx.b[lx.i] == '!' {
			lx.i++
		}
	}
	lx.skipSpaceComments()
	if kw == "impl" && lx.i < len(lx.b) && lx.b[lx.i] == '<' {
		// Skip the impl's generic parameters (best effort) to reach the type.
		depth := 0
		for lx.i < len(lx.b) {
			c := lx.b[lx.i]
			if lx.skipUnit() {
				continue
			}
			if c == '<' {
				depth++
			} else if c == '>' {
				depth--
				if depth == 0 {
					lx.i++
					break
				}
			}
			lx.i++
		}
		lx.skipSpaceComments()
	}
	if lx.i < len(lx.b) && isRustIdentStart(lx.b[lx.i]) {
		return lx.scanIdent()
	}
	return kw
}

// scanItemEnd finds an item's extent without consuming its body: to the
// closing } of a braced body (resuming at the {, which the main loop then
// walks, so methods inside an impl are seen) or past the ; of a declaration.
func (lx *rustLexer) scanItemEnd() (end, resume int) {
	depth := 0
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if lx.skipUnit() {
			continue
		}
		switch c {
		case '(', '[':
			depth++
			lx.i++
		case ')', ']':
			if depth > 0 {
				depth--
			}
			lx.i++
		case '{':
			if depth == 0 {
				brace := lx.i
				end := lx.matchBrace()
				return end, brace
			}
			lx.i++
		case ';':
			if depth == 0 {
				return lx.i + 1, lx.i + 1
			}
			lx.i++
		default:
			lx.i++
		}
	}
	return len(lx.b), len(lx.b)
}

// matchBrace matches from the { at lx.i to its closing } and leaves lx.i
// past it, over strings, literals and comments.
func (lx *rustLexer) matchBrace() int {
	depth := 0
	for lx.i < len(lx.b) {
		c := lx.b[lx.i]
		if lx.skipUnit() {
			continue
		}
		switch c {
		case '{':
			depth++
			lx.i++
		case '}':
			depth--
			lx.i++
			if depth == 0 {
				return lx.i
			}
		default:
			lx.i++
		}
	}
	return lx.i
}

// rustTestRows is the head file's test-side row extents: every inline
// #[cfg(test)] module whole (its helpers included), plus every marked test fn
// for a test outside one. Rows are git rows through source.extent.
func rustTestRows(blob []byte) [][2]int {
	src := newSource(blob)
	scan := rustScan(blob)
	var out [][2]int
	for _, r := range scan.testRanges {
		a, b := src.extent(r[0], r[1])
		out = append(out, [2]int{a, b})
	}
	for _, t := range scan.tests {
		a, b := src.extent(t.start, t.end)
		out = append(out, [2]int{a, b})
	}
	return out
}

func rustRowIn(rows [][2]int, row int) bool {
	for _, r := range rows {
		if row >= r[0] && row <= r[1] {
			return true
		}
	}
	return false
}

// rustHunkInTests reports whether every new-side line of a -U0 hunk is test
// code. A pure deletion has no new-side row of its own: NewStart is the row
// before the gap, and the gap is test code only when that row and the one
// after it lie in the same test extent. A deletion right before a test
// module, or right after one, is production.
func rustHunkInTests(h hunk, rows [][2]int) bool {
	if len(h.New) == 0 {
		for _, r := range rows {
			if h.NewStart >= r[0] && h.NewStart+1 <= r[1] {
				return true
			}
		}
		return false
	}
	for i := range h.New {
		if !rustRowIn(rows, h.NewStart+i) {
			return false
		}
	}
	return true
}

// rustRevertKeepingTests reverts the diff of one Rust production file except
// the hunks that are inside its head test modules. Rust's common inline test
// module shares the production file, so the whole-file revert used for a
// language without declaration operators would revert the test under check
// together with the production change.
func rustRevertKeepingTests(ctx context.Context, rc *runCtx, path string, baseSrc, headSrc []byte) []byte {
	rows := rustTestRows(headSrc)
	if len(rows) == 0 || len(baseSrc) == 0 {
		return baseSrc
	}
	hs, err := diffHunks(ctx, rc.repo, rc.mb, rc.head, path)
	if err != nil {
		return baseSrc
	}
	out := revertHunks(headSrc, hs, func(i int) bool { return !rustHunkInTests(hs[i], rows) })
	return out
}

// rustOffsetInRanges reports whether a byte offset lies in one of the scan's
// inline-test ranges.
func rustOffsetInRanges(pos int, ranges [][2]int) bool {
	for _, r := range ranges {
		if pos >= r[0] && pos < r[1] {
			return true
		}
	}
	return false
}

// rustProductionFns are the scan's function items outside its cfg(test)
// modules. Methods of an impl appear here too; the lexer resumes inside the
// impl body after recording the impl item itself.
func rustProductionFns(scan rustScanOut) []rustItem {
	var out []rustItem
	for _, it := range scan.items {
		if it.kind == "fn" && !rustOffsetInRanges(it.start, scan.testRanges) {
			out = append(out, it)
		}
	}
	return out
}

// rustTokenHash hashes a function's token stream, not its bytes: a function
// moved into another file or into a mod {} block keeps its tokens but changes
// its indentation, so raw text would call an unchanged move a change.
func rustTokenHash(src []byte) string {
	lx := &rustLexer{b: src}
	h := sha256.New()
	for lx.i < len(src) {
		start := lx.i
		if lx.skipUnit() {
			if src[start] == '/' { // a comment is not part of the token stream
				continue
			}
			h.Write([]byte{1})
			h.Write(src[start:lx.i])
			h.Write([]byte{0})
			continue
		}
		c := src[lx.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			lx.i++
			continue
		}
		if isRustIdentStart(c) {
			lx.scanIdent()
			h.Write([]byte{1})
			h.Write(src[start:lx.i])
			h.Write([]byte{0})
			continue
		}
		h.Write([]byte{2, c})
		lx.i++
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// rustFunctionIndex maps a function name to the token hashes of every body
// it has in the merge base. A head function whose (name, hash) is in the
// index was moved, not changed.
type rustFunctionIndex map[string][]string

// rustIndexFunctions adds every production function of src to the index.
func rustIndexFunctions(index rustFunctionIndex, src []byte) {
	for _, it := range rustProductionFns(rustScan(src)) {
		index[it.name] = append(index[it.name], rustTokenHash(src[it.start:min(it.end, len(src))]))
	}
}

// rustMutatedFns names the production functions the diff added or changed.
// index is the merge-base index of the function's crate: an unchanged move
// from another file (or into a mod block) keeps its token hash and stays out
// of the result. A nil index falls back to the single base file, for callers
// that only hold two blobs.
// A name shared by two impls is ambiguous to the lexer (impl context is not a
// module frame), so only functions unique under their bare name at head are
// mutated; the hunk mutants still cover the rest.
func rustMutatedFns(baseSrc, headSrc []byte, index rustFunctionIndex) []rustItem {
	hb := rustScan(headSrc)
	headFns := rustProductionFns(hb)
	headCount := map[string]int{}
	for _, it := range headFns {
		headCount[it.name]++
	}
	if index == nil {
		index = rustFunctionIndex{}
		rustIndexFunctions(index, baseSrc)
	}
	var out []rustItem
	for _, it := range headFns {
		if headCount[it.name] != 1 {
			continue
		}
		hashes := index[it.name]
		if len(hashes) == 0 {
			out = append(out, it)
			continue
		}
		if !slices.Contains(hashes, rustTokenHash(headSrc[it.start:min(it.end, len(headSrc))])) {
			out = append(out, it)
		}
	}
	return out
}

// rustBaseFunctionIndex indexes the merge-base functions of every changed
// Rust production file, grouped by the crate the file belongs to. A function
// moved between files of one crate is found here; a move across crates is not
// mistaken for one.
func (r *runner) rustBaseFunctionIndex(ctx context.Context) map[string]rustFunctionIndex {
	byCrate := map[string]rustFunctionIndex{}
	for _, p := range r.prod {
		if codeLang(p) != "rust" || r.status[p] == 'A' {
			continue
		}
		src, ok := r.rc.bl.get(ctx, r.rc.mb, p)
		if !ok {
			continue
		}
		crate := (rustAdapter{}).unitAt(ctx, r.rc, p)
		index := byCrate[crate]
		if index == nil {
			index = rustFunctionIndex{}
			byCrate[crate] = index
		}
		rustIndexFunctions(index, src)
	}
	return byCrate
}

// rustStubFunction returns src with one function body replaced by a diverging
// unimplemented!() expression. Unlike a whole-file revert this keeps the head
// signature and every new type or import, so the mutant's failure is a test
// panic inside the named function rather than a compile error.
func rustStubFunction(src []byte, it rustItem) []byte {
	if it.bodyStart <= 0 || it.bodyEnd <= it.bodyStart || it.bodyEnd > len(src) {
		return nil
	}
	out := make([]byte, 0, len(src))
	out = append(out, src[:it.bodyStart]...)
	out = append(out, []byte("\n        unimplemented!()\n    ")...)
	out = append(out, src[it.bodyEnd:]...)
	return out
}

// ---- running -------------------------------------------------------------------

// hasCargoPackage reports whether a Cargo.toml declares a [package].
func hasCargoPackage(toml string) bool {
	for _, ln := range strings.Split(toml, "\n") {
		if strings.TrimSpace(ln) == "[package]" {
			return true
		}
	}
	return false
}

// rustCrateRoot finds the Cargo package dir for a unit inside the clone:
// the unit dir itself or the nearest ancestor with a Cargo.toml that
// declares a [package], up to the clone root.
func rustCrateRoot(wt, unit string) (string, error) {
	d := filepath.Join(wt, unit)
	for {
		if b, err := os.ReadFile(filepath.Join(d, "Cargo.toml")); err == nil && hasCargoPackage(string(b)) {
			return d, nil
		}
		if d == wt || len(d) <= len(wt) {
			return "", fmt.Errorf("no Cargo package above %s", unit)
		}
		d = filepath.Dir(d)
	}
}

// rustPkgName reads the [package] name of a crate's Cargo.toml.
func rustPkgName(root string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(root, "Cargo.toml"))
	if err != nil {
		return "", false
	}
	inPkg := false
	for _, ln := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "[") {
			inPkg = t == "[package]"
			continue
		}
		if inPkg && strings.HasPrefix(t, "name") {
			if _, v, ok := strings.Cut(t, "="); ok {
				return strings.Trim(strings.TrimSpace(v), `"`), true
			}
		}
	}
	return "", false
}

type rustUnitFile struct {
	rel   string // repo-relative, slash form
	abs   string // path in the clone
	names []string
}

// rustUnitFiles lists the unit's Rust files that declare tests in the clone
// (test files and production files with an inline test module alike) and
// parses their test names.
func rustUnitFiles(rc *runCtx, unit string) []rustUnitFile {
	var out []rustUnitFile
	base := filepath.Join(rc.wt, unit)
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "target", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".rs") {
			return nil
		}
		rel, err := filepath.Rel(rc.wt, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		modulePath := rel
		if unit != "." {
			modulePath = strings.TrimPrefix(modulePath, filepath.ToSlash(unit)+"/")
		}
		prefix := rustModulePrefix(modulePath)
		var names []string
		for _, t := range rustScan(b).tests {
			name := t.name
			if prefix != "" {
				name = prefix + "::" + name
			}
			names = append(names, name)
		}
		if len(names) == 0 {
			return nil
		}
		out = append(out, rustUnitFile{rel: rel, abs: p, names: names})
		return nil
	})
	return out
}

// rustTargetCandidates names the cargo target selectors that can compile a
// file: tests/<name>.rs and tests/<dir>/main.rs are their own targets; a
// src file belongs to the lib target or to a bin that declares it.
func rustTargetCandidates(root, rel string) [][]string {
	rel = strings.TrimPrefix(rel, "./")
	if strings.HasPrefix(rel, "tests/") {
		rest := strings.TrimPrefix(rel, "tests/")
		switch {
		case !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".rs"):
			return [][]string{{"--test", strings.TrimSuffix(rest, ".rs")}}
		case strings.HasSuffix(rest, "/main.rs"):
			return [][]string{{"--test", strings.TrimSuffix(rest, "/main.rs")}}
		}
		// A support module under tests/<target>/ belongs to that target's
		// crate (tests/<target>.rs or tests/<target>/main.rs), though it has
		// no target of its own.
		target, _, nested := strings.Cut(rest, "/")
		if nested && (fileExists(filepath.Join(root, "tests", target+".rs")) || fileExists(filepath.Join(root, "tests", target, "main.rs"))) {
			return [][]string{{"--test", target}}
		}
		// tests/common/mod.rs has no target-shaped directory; it is a module
		// one or more integration roots import. List every integration target
		// and let the exact ids decide which one contains it.
		return rustIntegrationTargets(root)
	}
	var cands [][]string
	if fileExists(filepath.Join(root, "src", "lib.rs")) {
		cands = append(cands, []string{"--lib"})
	}
	if pkg, ok := rustPkgName(root); ok && fileExists(filepath.Join(root, "src", "main.rs")) {
		cands = append(cands, []string{"--bin", pkg})
	}
	if ents, err := os.ReadDir(filepath.Join(root, "src", "bin")); err == nil {
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".rs") {
				cands = append(cands, []string{"--bin", strings.TrimSuffix(e.Name(), ".rs")})
			}
			if e.IsDir() && fileExists(filepath.Join(root, "src", "bin", e.Name(), "main.rs")) {
				cands = append(cands, []string{"--bin", e.Name()})
			}
		}
	}
	return cands
}

// rustIntegrationTargets lists the conventional integration-test target
// selectors of a crate: tests/<name>.rs and tests/<name>/main.rs.
func rustIntegrationTargets(root string) [][]string {
	var out [][]string
	if ents, err := os.ReadDir(filepath.Join(root, "tests")); err == nil {
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".rs") {
				out = append(out, []string{"--test", strings.TrimSuffix(e.Name(), ".rs")})
			}
			if e.IsDir() && fileExists(filepath.Join(root, "tests", e.Name(), "main.rs")) {
				out = append(out, []string{"--test", e.Name()})
			}
		}
	}
	return out
}

// rustListIDs lists the exact libtest ids of one file's cargo target.
func rustListIDs(ctx context.Context, rc *runCtx, root, rel, pkg string) ([]string, error) {
	if inRoot, err := filepath.Rel(root, filepath.Join(rc.wt, filepath.FromSlash(rel))); err == nil {
		rel = filepath.ToSlash(inRoot)
	}
	cands := rustTargetCandidates(root, rel)
	if len(cands) == 0 {
		return nil, nil
	}
	var lastErr error
	var out []string
	listed := false
	for _, sel := range cands {
		args := []string{"test"}
		if pkg != "" {
			args = append(args, "-p", pkg)
		}
		args = append(args, sel...)
		args = append(args, "--", "--list", "--format", "terse")
		pr, err := rc.exec(ctx, root, "cargo", args...)
		if err != nil {
			return nil, err
		}
		if pr.Exit != 0 {
			lastErr = errors.New(strings.TrimSpace(tail(string(pr.Stderr)+string(pr.Stdout), 5)))
			continue
		}
		listed = true
		for _, ln := range strings.Split(string(pr.Stdout), "\n") {
			ln = strings.TrimSpace(ln)
			if id, ok := strings.CutSuffix(ln, ": test"); ok && id != "" && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	if listed {
		return out, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no cargo target for " + rel)
	}
	return nil, lastErr
}

// rustBaseName folds a libtest id onto its test fn: rstest cases report as
// "name[case]", libtest never reports a "[...]" inside an identifier.
func rustBaseName(id string) string {
	if base, _, ok := strings.Cut(id, "["); ok {
		return base
	}
	return id
}

// rustMatchIDs: the ids of one target whose test path is the parsed name or
// ends with it as a module path ("tests::guard" for the parsed "guard").
func rustMatchIDs(list []string, name string) []string {
	var out []string
	for _, id := range list {
		base := rustBaseName(id)
		if base == name || strings.HasSuffix(base, "::"+name) {
			out = append(out, id)
		}
	}
	return out
}

// rustPlanner maps parsed names onto exact libtest ids, one cargo --list per
// file target, cached per file.
type rustPlanner struct {
	ctx   context.Context
	rc    *runCtx
	root  string
	pkg   string
	lists map[string][]string // file rel -> target ids
	errs  map[string]string   // file rel -> why its list failed
	sels  map[string]bool     // cargo target selector key -> used by a mapped id
}

func (p *rustPlanner) listOf(f rustUnitFile) []string {
	if v, ok := p.lists[f.rel]; ok {
		return v
	}
	out, err := rustListIDs(p.ctx, p.rc, p.root, f.rel, p.pkg)
	if err != nil {
		p.errs[f.rel] = err.Error()
		out = nil
	}
	p.lists[f.rel] = out
	return out
}

// mapName addresses one parsed name of unit u: every id of every file of
// the unit that declares it, folded back onto key(u, name). It returns the
// number of ids found.
func (p *rustPlanner) mapName(idToKey map[string]string, ids *[]string, u, n string, files []rustUnitFile) int {
	got := 0
	for _, f := range files {
		if !slices.Contains(f.names, n) {
			continue
		}
		before := got
		for _, id := range rustMatchIDs(p.listOf(f), n) {
			k := key(u, n)
			if prev, ok := idToKey[id]; ok && prev != k {
				continue // two names of one unit claim one id: first wins, deterministically
			}
			idToKey[id] = k
			if ids != nil && !slices.Contains(*ids, id) {
				*ids = append(*ids, id)
			}
			got++
		}
		if got == before {
			continue
		}
		rel := f.rel
		if inRoot, err := filepath.Rel(p.root, filepath.Join(p.rc.wt, filepath.FromSlash(rel))); err == nil {
			rel = filepath.ToSlash(inRoot)
		}
		for _, sel := range rustTargetCandidates(p.root, rel) {
			p.sels[strings.Join(sel, "\x1f")] = true
		}
	}
	return got
}

// rustPlan maps the run's keys onto exact libtest ids. With named (only !=
// nil) only the wanted names are addressed and the ids are returned for the
// --exact filter; without it every test of the unit's files is mapped and
// the run itself carries no filter. idToKey folds every result line back
// onto its key; ids that map to nothing (a test in a production file's
// inline module) are dropped from the results.
func (rustAdapter) rustPlan(ctx context.Context, rc *runCtx, root string, units []string, wanted map[string][]string, named bool, res *runResult) (ids []string, idToKey map[string]string, selectors [][]string) {
	idToKey = map[string]string{}
	p := rustPlanner{ctx: ctx, rc: rc, root: root, lists: map[string][]string{}, errs: map[string]string{}, sels: map[string]bool{}}
	if pkg, ok := rustPkgName(root); ok {
		p.pkg = pkg
	}
	for _, u := range units {
		files := rustUnitFiles(rc, u)
		var names []string
		if named {
			names = wanted[u]
		} else {
			for _, f := range files {
				names = append(names, f.names...)
			}
		}
		mapped := 0
		for _, n := range names {
			mapped += p.mapName(idToKey, &ids, u, n, files)
		}
		if named && len(names) > 0 && mapped == 0 {
			msg := "no libtest id matches the parsed test names of " + u
			for _, f := range files {
				if e, ok := p.errs[f.rel]; ok {
					msg = e
					break
				}
			}
			res.UnitErr[u] = msg
		}
	}
	var keys []string
	for k := range p.sels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		selectors = append(selectors, strings.Split(k, "\x1f"))
	}
	return ids, idToKey, selectors
}

// rustCrateGroup: the units of one run that share a Cargo package.
type rustCrateGroup struct {
	root  string
	units []string
}

// rustCrates groups the units by their Cargo package in the clone, noting
// the units that are absent or have no package.
func rustCrates(rc *runCtx, units []string, res *runResult) []rustCrateGroup {
	crateOf := map[string]string{}
	var order []string
	for _, u := range units {
		if _, err := os.Stat(filepath.Join(rc.wt, u)); err != nil {
			res.UnitErr[u] = "test dir absent in this variant"
			continue
		}
		root, err := rustCrateRoot(rc.wt, u)
		if err != nil {
			res.UnitErr[u] = err.Error()
			continue
		}
		if _, ok := crateOf[root]; !ok {
			order = append(order, root)
		}
		crateOf[u] = root
	}
	sort.Strings(order)
	var out []rustCrateGroup
	for _, root := range order {
		var us []string
		for _, u := range units {
			if crateOf[u] == root {
				us = append(us, u)
			}
		}
		sort.Strings(us)
		out = append(out, rustCrateGroup{root: root, units: us})
	}
	return out
}

func rustRunArgs(root string, ids []string, selectors [][]string, filtered bool) []string {
	args := []string{"test"}
	if pkg, ok := rustPkgName(root); ok {
		args = append(args, "-p", pkg)
	}
	if filtered && len(selectors) > 0 {
		for _, sel := range selectors {
			args = append(args, sel...)
		}
	} else {
		args = append(args, "--tests")
	}
	args = append(args, "--no-fail-fast")
	if filtered {
		args = append(args, "--", "--exact")
		args = append(args, ids...)
	}
	return args
}

func (rustAdapter) run(ctx context.Context, rc *runCtx, units []string, only []string) (runResult, error) {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	wanted := map[string][]string{} // unit -> names
	for _, k := range only {
		u, n := splitKey(k)
		wanted[u] = append(wanted[u], n)
	}
	var cmds []string
	for _, g := range rustCrates(rc, units, &res) {
		ids, idToKey, selectors := rustAdapter{}.rustPlan(ctx, rc, g.root, g.units, wanted, only != nil, &res)
		if only != nil && len(ids) == 0 {
			continue // nothing mappable: the keys stay absent
		}
		args := rustRunArgs(g.root, ids, selectors, only != nil)
		cmd := "cargo " + strings.Join(args, " ")
		cmds = append(cmds, cmd)
		pr, err := rc.exec(ctx, g.root, "cargo", args...)
		if err != nil {
			return res, err
		}
		if pr.TimedOut {
			res.Deadline = true
		}
		rustParseOutput(pr, idToKey, &res, g.units)
	}
	res.Cmd = strings.Join(cmds, " ; ")
	return res, nil
}

// ---- parsing the run's output ---------------------------------------------------

// rustResultLine reads a libtest verdict line: "test <id> ... ok|FAILED|ignored".
func rustResultLine(ln string) (id, status string, ok bool) {
	body, isTest := strings.CutPrefix(ln, "test ")
	if !isTest {
		return "", "", false
	}
	i := strings.LastIndex(body, " ... ")
	if i <= 0 {
		return "", "", false
	}
	return body[:i], strings.TrimSpace(body[i+len(" ... "):]), true
}

// rustFailureStart reads the head of a failure output section:
// "---- <id> stdout ----" (or stderr).
func rustFailureStart(ln string) (string, bool) {
	rest, ok := strings.CutPrefix(ln, "---- ")
	if !ok {
		return "", false
	}
	for _, suf := range []string{" stdout ----", " stderr ----"} {
		if id, _, ok := strings.Cut(rest, suf); ok {
			return strings.TrimSpace(id), true
		}
	}
	return "", false
}

// rustOutput folds a cargo test run's lines onto runResult.
type rustOutput struct {
	res       *runResult
	idToKey   map[string]string
	out       map[string]*strings.Builder // key -> failure output
	hadOutput map[string]bool
	capKey    string
	capturing bool
	sawTest   bool
}

func rustParseOutput(pr procResult, idToKey map[string]string, res *runResult, units []string) {
	p := &rustOutput{res: res, idToKey: idToKey, out: map[string]*strings.Builder{}, hadOutput: map[string]bool{}}
	sc := bufio.NewScanner(bytes.NewReader(pr.Stdout))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		p.line(sc.Text())
	}
	p.finish(pr, units)
}

func (p *rustOutput) line(ln string) {
	if p.capturing {
		p.captureLine(ln)
		return
	}
	if id, ok := rustFailureStart(ln); ok {
		if k := p.keyOf(id); k != "" {
			p.out[k] = &strings.Builder{}
			p.capKey, p.capturing = k, true
		}
		return
	}
	if id, status, ok := rustResultLine(ln); ok {
		p.sawTest = true
		p.verdict(id, status)
	}
}

func (p *rustOutput) captureLine(ln string) {
	if ln == "failures:" || strings.HasPrefix(ln, "test result:") || strings.HasPrefix(ln, "---- ") {
		if b := p.out[p.capKey]; b != nil && b.Len() > 0 {
			p.hadOutput[p.capKey] = true
		}
		p.capturing, p.capKey = false, ""
		if strings.HasPrefix(ln, "---- ") {
			p.line(ln) // a new failure section starts here
		}
		return
	}
	if b := p.out[p.capKey]; b != nil && b.Len() < 64<<10 {
		b.WriteString(ln)
		b.WriteByte('\n')
	}
}

func (p *rustOutput) keyOf(id string) string {
	if k, ok := p.idToKey[id]; ok {
		return k
	}
	if b := rustBaseName(id); b != id {
		if k, ok := p.idToKey[b]; ok {
			return k
		}
	}
	return ""
}

func (p *rustOutput) verdict(id, status string) {
	k := p.keyOf(id)
	if k == "" {
		return
	}
	var t tres
	switch status {
	case "ok":
		t = tres{O: oPass}
	case "FAILED":
		t = tres{O: oFail} // the message is attached once the failure section is read
	case "ignored":
		t = tres{O: oSkip}
	default:
		return
	}
	prev, seen := p.res.Tests[k] // rstest cases and repeated ids: fail > error > pass > skip
	if !seen || rank(t.O) > rank(prev.O) {
		p.res.Tests[k] = t
	}
}

func (p *rustOutput) finish(pr procResult, units []string) {
	for k, b := range p.out {
		if p.hadOutput[k] && b.Len() > 0 {
			if t, ok := p.res.Tests[k]; ok && t.O == oFail {
				t.Msg = tail(b.String(), 30)
				p.res.Tests[k] = t
			}
		}
	}
	if !p.sawTest && pr.Exit != 0 {
		msg := rustBuildErr(pr)
		for _, u := range units {
			if _, ok := p.res.UnitErr[u]; !ok {
				p.res.UnitErr[u] = msg
			}
		}
	}
}

// rustBuildErr is the fixed build-failure text of a run that reported no test:
// cargo's own error lines, from stderr first.
func rustBuildErr(pr procResult) string {
	var lines []string
	for _, src := range []string{string(pr.Stderr), string(pr.Stdout)} {
		for _, ln := range strings.Split(src, "\n") {
			t := strings.TrimSpace(ln)
			if strings.HasPrefix(t, "error") || strings.HasPrefix(t, "warning: build failed") {
				if len(lines) < 5 {
					lines = append(lines, t)
				}
			}
		}
		if len(lines) > 0 {
			break
		}
	}
	if len(lines) == 0 {
		return fmt.Sprintf("cargo test failed (exit %d): %s", pr.Exit, tail(string(pr.Stderr)+string(pr.Stdout), 10))
	}
	return "build failed: " + strings.Join(lines, "\n")
}

// ---- coverage --------------------------------------------------------------------

// cover runs the target tests with cargo llvm-cov at head. Without the tool
// it is "not measured", never a failed run.
func (rustAdapter) cover(ctx context.Context, rc *runCtx, units, only []string, prod map[string][]int) (coverResult, error) {
	if _, err := exec.LookPath("cargo-llvm-cov"); err != nil {
		return coverResult{Reason: "cargo llvm-cov is not installed: Rust coverage is not measured"}, nil
	}
	wanted := map[string][]string{}
	for _, k := range only {
		u, n := splitKey(k)
		wanted[u] = append(wanted[u], n)
	}
	dummy := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	expected := map[string]string{}
	for p := range prod {
		pathFilter(cloneCoverKeys(rc, p), p, expected)
	}
	filter := coverFilter{keys: expected, lines: prod}
	var cmds []string
	cov := map[string]map[int]bool{}
	for i, g := range rustCrates(rc, units, &dummy) {
		// The coverage run addresses exactly what the run addressed: the
		// wanted names, mapped the same way.
		ids, _, _ := rustAdapter{}.rustPlan(ctx, rc, g.root, g.units, wanted, true, &dummy)
		if len(ids) == 0 {
			continue
		}
		prof := filepath.Join(rc.iso.tmp, fmt.Sprintf("oxred-cover-rust-%d.lcov", i))
		lines, cmd, reason, err := rustCoverCrate(ctx, rc, g.root, ids, prof, filter)
		if err != nil {
			return coverResult{Cmd: strings.Join(append(cmds, cmd), " ; ")}, err
		}
		cmds = append(cmds, cmd)
		if reason != "" {
			return coverResult{Reason: reason, Cmd: strings.Join(cmds, " ; ")}, nil
		}
		mergeCoverLines(cov, lines)
	}
	if len(cmds) == 0 {
		return coverResult{Reason: "no test id of the targets is present in the tree"}, nil
	}
	return coverResult{Lines: cov, Cmd: strings.Join(cmds, " ; ")}, nil
}

func rustCoverCrate(ctx context.Context, rc *runCtx, root string, ids []string, prof string, filter coverFilter) (lines map[string]map[int]bool, cmd, reason string, err error) {
	args := []string{"llvm-cov"}
	if pkg, ok := rustPkgName(root); ok {
		args = append(args, "-p", pkg)
	}
	args = append(args, "--tests", "--lcov", "--output-path="+prof, "--", "--exact")
	args = append(args, ids...)
	cmd = "cargo " + strings.Join(args, " ")
	pr, err := rc.exec(ctx, root, "cargo", args...)
	if err != nil {
		return nil, cmd, "", err
	}
	if pr.Exit != 0 {
		return nil, cmd, fmt.Sprintf("cargo llvm-cov failed (exit %d)", pr.Exit), nil
	}
	m, perr := readAndParseReport(ctx, prof, rc.iso.tmp, func(pctx context.Context, data []byte) (map[string]map[int]bool, error) {
		return parseRustCover(pctx, data, filter)
	})
	if perr != nil {
		return nil, cmd, perr.Error(), nil
	}
	return m, cmd, "", nil
}

// parseRustCover reads an llvm-cov lcov report: SF: opens a file record (only
// the fixed trusted keys are kept), DA:LINE,COUNT marks one line, covered
// when its count is above zero.
func parseRustCover(ctx context.Context, data []byte, filter coverFilter) (map[string]map[int]bool, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024), maxProfileLineBytes)
	out := map[string]map[int]bool{}
	cur := ""
	iterations := 0
	for sc.Scan() {
		iterations++
		if iterations%2048 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ln := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(ln, "SF:"):
			cur = ""
			if rel, _, ok := filter.lookup(strings.TrimSpace(ln[len("SF:"):])); ok {
				cur = rel
				if out[cur] == nil {
					out[cur] = map[int]bool{}
				}
			}
		case strings.HasPrefix(ln, "DA:") && cur != "":
			parts := strings.Split(strings.TrimSpace(ln[len("DA:"):]), ",")
			if len(parts) < 2 {
				return nil, errMalformedReport
			}
			line, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
			count, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err1 != nil || err2 != nil || line < 1 {
				return nil, errMalformedReport
			}
			out[cur][line] = count > 0
		}
	}
	return out, nil
}

// ---- toolchain resolution and the pre-sandbox fetch -------------------------------

// ---- toolchain resolution ---------------------------------------------------------

// rustToolchain is the toolchain one crate root runs on. Every cargo call of
// that crate uses these absolute binaries, so the working directory cannot
// choose a different toolchain; the name is pinned for any shim a build script
// invokes.
type rustToolchain struct {
	name                  string
	cargo, rustc, rustdoc string
	binDir                string
	dirs                  []string // install paths the sandbox must read
}

func (t rustToolchain) env() []string {
	var out []string
	if t.cargo != "" {
		out = append(out, "CARGO="+t.cargo)
	}
	if t.rustc != "" {
		out = append(out, "RUSTC="+t.rustc)
	}
	if t.rustdoc != "" {
		out = append(out, "RUSTDOC="+t.rustdoc)
	}
	if t.name != "" {
		out = append(out, "RUSTUP_TOOLCHAIN="+t.name)
	}
	return out
}

// callerCargoHome is the caller's real cargo home: CARGO_HOME when set, else
// ~/.cargo. The sandbox denies it explicitly wherever it is.
func callerCargoHome() string {
	if v := os.Getenv("CARGO_HOME"); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
		return v
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".cargo")
	}
	return ""
}

// resolveRustToolchains resolves one record per crate root before the test
// env and the sandbox profile are built. It runs only when the diff touches a
// Rust file, so a Go-only run never probes rustup.
func (iso *isolation) resolveRustToolchains(ctx context.Context, rc *runCtx) error {
	hasRust := false
	for _, c := range rc.changes {
		if strings.HasSuffix(c.Path, ".rs") {
			hasRust = true
			break
		}
	}
	if !hasRust {
		return nil
	}
	roots := rustPackageRoots(rc.wt)
	if len(roots) == 0 {
		roots = []string{rc.wt}
	}
	rustup, _ := exec.LookPath("rustup")
	managed := rustupManagesCargo(iso.bins["cargo"], rustup)
	for _, root := range roots {
		name, err := rustToolchainName(ctx, rc, root, rc.wt)
		if err != nil {
			return err
		}
		t, err := iso.resolveRustToolchain(ctx, rc, name, rustup, managed)
		if err != nil {
			return err
		}
		iso.rustTools[filepath.Clean(root)] = t
		if real, err := filepath.EvalSymlinks(root); err == nil {
			iso.rustTools[filepath.Clean(real)] = t
		}
	}
	return nil
}

// rustPackageRoots lists the crates the clone holds: every Cargo.toml with a
// [package] section, in the same skipped trees cargoFetch walks.
func rustPackageRoots(wt string) []string {
	var roots []string
	_ = filepath.WalkDir(wt, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "target", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Cargo.toml" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err == nil && hasCargoPackage(string(b)) {
			roots = append(roots, filepath.Dir(p))
		}
		return nil
	})
	sort.Strings(roots)
	return roots
}

// rustToolchainName reads the crate's toolchain file ourselves, from the crate
// root up to the clone root. rustup is never left to read it from a working
// directory. A path toolchain points at binaries the repository chooses and is
// refused.
func rustToolchainName(ctx context.Context, rc *runCtx, root, wt string) (string, error) {
	rel, err := filepath.Rel(wt, root)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = "."
	}
	dir := filepath.ToSlash(rel)
	for {
		for _, name := range []string{"rust-toolchain.toml", "rust-toolchain"} {
			p := name
			if dir != "." {
				p = dir + "/" + name
			}
			src, ok := rustHeadFile(ctx, rc, p)
			if !ok {
				continue
			}
			return parseRustToolchain(p, src)
		}
		if dir == "." {
			return "", nil
		}
		dir = filepath.ToSlash(filepath.Dir(dir))
	}
}

func rustHeadFile(ctx context.Context, rc *runCtx, path string) ([]byte, bool) {
	if rc.bl != nil && rc.head != "" {
		if b, ok := rc.bl.get(ctx, rc.head, path); ok {
			return b, true
		}
	}
	if rc.wt != "" {
		b, err := os.ReadFile(filepath.Join(rc.wt, filepath.FromSlash(path)))
		return b, err == nil
	}
	return nil, false
}

// parseRustToolchain takes channel only. The TOML form is the modern one; a
// plain first line is the legacy rust-toolchain file.
func parseRustToolchain(path string, src []byte) (string, error) {
	var cfg struct {
		Toolchain struct {
			Channel string `toml:"channel"`
			Path    string `toml:"path"`
		} `toml:"toolchain"`
	}
	if _, err := toml.Decode(string(src), &cfg); err == nil {
		if cfg.Toolchain.Path != "" {
			return "", &envError{msg: fmt.Sprintf("%s names a path toolchain (%s): oxred runs only a named rustup toolchain, never binaries the repository points at", path, cfg.Toolchain.Path), brief: "Rust toolchain file selects a path toolchain"}
		}
		return cfg.Toolchain.Channel, nil
	}
	if strings.HasSuffix(path, ".toml") {
		return "", &envError{msg: path + " does not parse as a rust-toolchain.toml; fix its [toolchain] channel or remove it", brief: "Rust toolchain file does not parse"}
	}
	for _, ln := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "path") || strings.HasPrefix(t, "[") {
			return "", &envError{msg: path + " does not name a channel; oxred cannot resolve it", brief: "Rust toolchain file names no channel"}
		}
		return t, nil
	}
	return "", nil
}

// rustupManagesCargo reports whether the cargo on PATH is rustup's proxy: on
// Unix rustup installs cargo as a hardlink to the rustup binary. A standalone
// cargo (Homebrew, a test stand-in) is used directly instead.
func rustupManagesCargo(cargo, rustup string) bool {
	if cargo == "" || rustup == "" {
		return false
	}
	a, err1 := os.Stat(cargo)
	b, err2 := os.Stat(rustup)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

func (iso *isolation) resolveRustToolchain(ctx context.Context, rc *runCtx, name, rustup string, managed bool) (rustToolchain, error) {
	if name == "" && (!managed || rustup == "") {
		return iso.directRustToolchain(ctx)
	}
	if rustup == "" {
		return rustToolchain{}, &envError{msg: fmt.Sprintf("the crate's rust-toolchain file names %s but rustup is not on PATH; install it with `rustup toolchain install %s`", name, name), brief: "Rust toolchain needs rustup"}
	}
	env := rustupEnv(iso)
	if name == "" {
		pr, err := runProc(ctx, iso.run, env, time.Minute, rustup, "show", "active-toolchain")
		if err != nil || pr.Exit != 0 {
			detail := strings.TrimSpace(tail(string(pr.Stderr), 2))
			if err != nil {
				detail = err.Error()
			}
			return rustToolchain{}, &envError{msg: fmt.Sprintf("rustup has no default toolchain: %s (install one with `rustup toolchain install stable`, or name it in rust-toolchain.toml)", detail), brief: "Rust toolchain unusable: rustup has no default"}
		}
		fields := strings.Fields(string(pr.Stdout))
		if len(fields) == 0 {
			return rustToolchain{}, &envError{msg: "rustup show active-toolchain printed no toolchain; install one with `rustup toolchain install stable`", brief: "Rust toolchain unusable: rustup has no default"}
		}
		name = fields[0]
	}
	which := func(tool string) (string, error) {
		pr, err := runProc(ctx, iso.run, env, time.Minute, rustup, "which", "--toolchain", name, tool)
		if err != nil || pr.Exit != 0 {
			detail := strings.TrimSpace(tail(string(pr.Stderr), 2))
			if err != nil {
				detail = err.Error()
			}
			return "", &envError{msg: fmt.Sprintf("the Rust toolchain %s does not provide %s: %s (install it with `rustup toolchain install %s`)", name, tool, detail, name), brief: reasonf("Rust toolchain unusable: %s is missing", tool)}
		}
		p := strings.TrimSpace(string(pr.Stdout))
		if !filepath.IsAbs(p) {
			return "", &envError{msg: fmt.Sprintf("rustup which --toolchain %s %s returned %q, want an absolute path", name, tool, p), brief: "Rust toolchain unusable: rustup returned no absolute binary"}
		}
		return p, nil
	}
	cargo, err := which("cargo")
	if err != nil {
		return rustToolchain{}, err
	}
	rustc, err := which("rustc")
	if err != nil {
		return rustToolchain{}, err
	}
	rustdoc, err := which("rustdoc")
	if err != nil {
		return rustToolchain{}, err
	}
	t := newRustToolchain(name, cargo, rustc, rustdoc)
	if err := iso.checkRustCargo(ctx, t); err != nil {
		return rustToolchain{}, err
	}
	return t, nil
}

// directRustToolchain is the no-rustup case: a standalone cargo (Homebrew, or
// a caller without rustup) is used by its absolute path.
func (iso *isolation) directRustToolchain(ctx context.Context) (rustToolchain, error) {
	cargo := iso.bins["cargo"]
	if cargo == "" {
		if b, err := exec.LookPath("cargo"); err == nil {
			cargo = b
		}
	}
	if cargo == "" {
		return rustToolchain{}, &envError{msg: "no Rust toolchain: cargo is not on PATH (install one with rustup, or set RUSTUP_HOME and CARGO_HOME)", brief: "Rust toolchain unusable: cargo is missing"}
	}
	rustc, _ := exec.LookPath("rustc")
	rustdoc, _ := exec.LookPath("rustdoc")
	dir := filepath.Dir(cargo)
	if rustc == "" && fileExists(filepath.Join(dir, "rustc")) {
		rustc = filepath.Join(dir, "rustc")
	}
	if rustdoc == "" && fileExists(filepath.Join(dir, "rustdoc")) {
		rustdoc = filepath.Join(dir, "rustdoc")
	}
	t := newRustToolchain("", cargo, rustc, rustdoc)
	if err := iso.checkRustCargo(ctx, t); err != nil {
		return rustToolchain{}, err
	}
	return t, nil
}

func newRustToolchain(name, cargo, rustc, rustdoc string) rustToolchain {
	t := rustToolchain{name: name, cargo: cargo, rustc: rustc, rustdoc: rustdoc, binDir: filepath.Dir(cargo)}
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		one := func(q string) {
			q = filepath.Clean(q)
			if !seen[q] {
				seen[q] = true
				t.dirs = append(t.dirs, q)
			}
		}
		one(p)
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return
		}
		real = filepath.Clean(real)
		one(real)
		dir := filepath.Dir(real)
		one(dir)
		if filepath.Base(dir) == "bin" {
			one(filepath.Dir(dir))
		}
	}
	add(t.binDir)
	add(cargo)
	add(rustc)
	add(rustdoc)
	return t
}

// checkRustCargo proves the resolved absolute cargo runs before any test
// code does: a broken toolchain is the caller's environment, not a verdict.
func (iso *isolation) checkRustCargo(ctx context.Context, t rustToolchain) error {
	env := testEnv(append(iso.rustEnv(), t.env()...)...)
	pr, err := runProc(ctx, iso.run, env, time.Minute, t.cargo, "--version")
	if err != nil || pr.Exit != 0 {
		detail := strings.TrimSpace(tail(string(pr.Stderr), 2))
		if err != nil {
			detail = err.Error()
		}
		return &envError{msg: fmt.Sprintf("the Rust toolchain does not run: cargo --version: %s (install a default toolchain with rustup, or set RUSTUP_HOME and CARGO_HOME)", detail), brief: "Rust toolchain unusable: cargo does not run"}
	}
	return nil
}

func rustupEnv(iso *isolation) []string {
	env := envDrop(cleanEnv(), "RUSTUP_TOOLCHAIN", "RUSTC", "RUSTDOC", "CARGO")
	if iso.rustupHome != "" {
		env = envOverlay(env, "RUSTUP_HOME="+iso.rustupHome)
	}
	return env
}

// cargoFetch downloads the registry dependencies of every package manifest
// in the clone into the run's private cargo home (the go mod download twin):
// the sandboxed runs then build from it with the network closed. It runs from
// the run dir, not the crate, so the crate's own .cargo/config.toml and
// rust-toolchain file do not steer it, with the private cargo home, so no
// caller config, credentials or cache are in reach.
func cargoFetch(ctx context.Context, iso *isolation, wt string) []string {
	var notes []string
	_ = filepath.WalkDir(wt, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "target", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Cargo.toml" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !hasCargoPackage(string(b)) {
			return nil
		}
		bin := "cargo"
		if b := iso.bins["cargo"]; b != "" {
			bin = b
		}
		env := iso.fetchEnv
		if t, ok := iso.rustToolchainForDir(filepath.Dir(p)); ok {
			bin = t.cargo
			env = iso.fetchEnvFor(filepath.Dir(p))
		}
		pr, err := runProc(ctx, iso.run, env, 10*time.Minute, bin, "fetch", "--manifest-path", p)
		if err != nil || pr.Exit != 0 {
			notes = append(notes, fmt.Sprintf("cargo fetch in %s: %v %s", strings.TrimPrefix(filepath.Dir(p), wt), err, tail(string(pr.Stderr), 3)))
		}
		return nil
	})
	return notes
}
