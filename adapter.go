// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

type outcome string

const (
	oPass   outcome = "pass"
	oFail   outcome = "fail"   // the test ran and failed (assertion, panic, timeout inside the test)
	oError  outcome = "error"  // build / collection / setup failure: the test never ran
	oSkip   outcome = "skip"   // skip, xfail, todo
	oAbsent outcome = "absent" // not collected / filter matched nothing
)

type tres struct {
	O   outcome `json:"outcome"`
	Msg string  `json:"msg,omitempty"`
}

// runResult is one test-command run. Keys are unit + "::" + name.
type runResult struct {
	Tests   map[string]tres
	UnitErr map[string]string // unit -> build/collection/setup error
	Cmd     string
	// Typed evidence read by the line mutant pass only (classifyLineMutant);
	// every other rung reads Tests and UnitErr. Deadline: a command of the
	// run was ended by oxred's own termination deadline (procResult.TimedOut):
	// what it did not report is unknown. GoTimeout: unit -> go's own -timeout
	// alarm ended the package. BuildFail: unit -> the package did not compile
	// (its "[build failed]" frame, not a "[setup failed]" load error).
	Deadline  bool
	GoTimeout map[string]bool
	BuildFail map[string]bool
}

func (r *runResult) mark(m *map[string]bool, u string) {
	if *m == nil {
		*m = map[string]bool{}
	}
	(*m)[u] = true
}

// mergeEvidence adds src's typed evidence to r.
func (r *runResult) mergeEvidence(src runResult) {
	r.Deadline = r.Deadline || src.Deadline
	for u := range src.GoTimeout {
		r.mark(&r.GoTimeout, u)
	}
	for u := range src.BuildFail {
		r.mark(&r.BuildFail, u)
	}
}

func (r runResult) get(key, unit string) tres {
	if t, ok := r.Tests[key]; ok {
		return t
	}
	if e, ok := r.UnitErr[unit]; ok {
		return tres{O: oError, Msg: e}
	}
	return tres{O: oAbsent}
}

// testDecl is one test function found by static parsing.
type testDecl struct {
	Name       string   `json:"name"`
	Start, End int      `json:"-"`
	Body       string   `json:"-"`
	Refs       []string `json:"-"`
}

type parsed struct {
	Tests   []testDecl
	Helpers map[string]string // non-test top-level name -> hash of its text
	Spans   []declSpan        // the row extent of every helper (diff-side unidentified check)
	// Opaque: the row extents of declarations the runner treats as tests but
	// the parse does not address (a testify suite method, Fuzz, Example), with
	// the shape's name, so an unidentified finding can say what it is.
	Opaque []opaqueSpan
	// Code is the file's text, one entry per row (split on "\n", git's rule),
	// with every byte of every comment (and, for TypeScript, every string,
	// regular expression and template literal part) replaced by a space: what
	// is left is the code the language's own lexer sees, so a pattern that looks
	// for an assertion never matches text a comment or a literal quotes. Each
	// parse fills it from the ranges of the language's own parser (go/parser, the
	// TypeScript scanner, Python's tokenize); nil when they could not be
	// trusted (see source.mask).
	Code []string
	// RowStart is the byte offset where each git row starts.
	RowStart []int
}

// declSpan is one declaration's extent: its name and 1-based rows (git's, from
// source.extent: every row in this file is computed there).
type declSpan struct {
	Name             string
	Start, End       int
	StartOff, EndOff int // byte range of the helper; both 0 = unknown
}

// ownsAt reports whether a helper owns the byte at (no, col) on its git row.
func (ps parsed) ownsAt(no, col int) bool {
	for _, s := range ps.Spans {
		if no < s.Start || no > s.End {
			continue
		}
		if s.EndOff == 0 || no < 1 || no > len(ps.RowStart) {
			return true
		}
		if off := ps.RowStart[no-1] + col; off >= s.StartOff && off < s.EndOff {
			return true
		}
	}
	return false
}

// opaqueSpan is one such declaration: name, rows and a short shape name.
type opaqueSpan struct {
	Name       string
	Start, End int
	Shape      string
}

// unitResolver is an adapter whose unit depends on repository files (Rust:
// the nearest Cargo package manifest), not on the test file's path alone.
// unit remains the path-only fallback; adapterUnit is the one caller.
type unitResolver interface {
	unitAt(ctx context.Context, rc *runCtx, path string) string
}

func adapterUnit(ctx context.Context, rc *runCtx, a adapter, path string) string {
	if r, ok := a.(unitResolver); ok {
		return r.unitAt(ctx, rc, path)
	}
	return a.unit(path)
}

// adapter is one language's test runner. One place defines each.
type adapter interface {
	name() string
	owns(path string) bool
	// unit is the path-only runner scope: Go a package dir, pytest/vitest the
	// file, Rust its file's dir as a fallback (adapterUnit resolves the crate).
	unit(path string) string
	// parse finds tests statically in src (the file at path, any revision).
	parse(ctx context.Context, rc *runCtx, path string, src []byte) (parsed, error)
	// run runs whole units, or only the named tests (keys) when only != nil.
	run(ctx context.Context, rc *runCtx, units []string, only []string) (runResult, error)
	// cover runs the named tests (keys) at head with coverage on and answers
	// which trusted changed lines the report covers. prod maps each changed
	// production file of this language to its sorted new-side line numbers.
	// A non-empty Reason with nil Lines is "not measured, and why", never a
	// failed run.
	cover(ctx context.Context, rc *runCtx, units, only []string, prod map[string][]int) (coverResult, error)
	// scope lists every test file in a unit at head (Go: all _test.go of the package).
	scope(ctx context.Context, rc *runCtx, unit string) []string
}

func key(unit, name string) string { return unit + "::" + name }

func splitKey(k string) (unit, name string) {
	i := strings.Index(k, "::")
	if i < 0 {
		return "", k
	}
	return k[:i], k[i+2:]
}

func hashText(s string) string {
	var b strings.Builder
	for _, ln := range strings.Split(s, "\n") {
		b.WriteString(strings.TrimSpace(ln))
		b.WriteByte('\n')
	}
	h := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(h[:8])
}

// oneJSONDoc / oneXMLDoc decode a runner's report from the fd-3 pipe. The
// stream must hold exactly one document, from a runner that exited rather
// than being killed: a test that writes its own document into the pipe, or
// kills the runner before it reports, gets an error, not a verdict.
func oneJSONDoc(pr procResult, v any) error {
	if err := reportUsable(pr); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(pr.Report))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("unreadable: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more than one document in the report stream (a test wrote into it?)")
	}
	return nil
}

func oneXMLDoc(pr procResult, v any) error {
	if err := reportUsable(pr); err != nil {
		return err
	}
	dec := xml.NewDecoder(bytes.NewReader(pr.Report))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("unreadable: %v", err)
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unreadable after the document: %v", err)
		}
		if cd, ok := tok.(xml.CharData); ok && len(bytes.TrimSpace(cd)) == 0 {
			continue
		}
		return errors.New("more than one document in the report stream (a test wrote into it?)")
	}
}

func reportUsable(pr procResult) error {
	switch {
	case pr.Signaled:
		return errors.New("the runner was killed by a signal")
	case len(bytes.TrimSpace(pr.Report)) == 0:
		return errors.New("none written")
	}
	return nil
}
