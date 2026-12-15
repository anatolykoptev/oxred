// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"go/token"
	"strings"
)

// source is one file's exact bytes and the single table that turns a byte
// offset into a row. A row is what git numbers: a line ends at a line feed and
// nowhere else. Every parser speaks offsets (Go's own positions, and the
// scripts for Python and TypeScript, whose line counters also break at a lone
// carriage return or at U+2028), so no row is ever computed by anything but
// row below.
type source struct {
	blob []byte
	f    *token.File
}

func newSource(blob []byte) *source {
	f := token.NewFileSet().AddFile("", -1, len(blob))
	f.SetLinesForContent(blob) // starts a line after each '\n', and only there
	return &source{blob: blob, f: f}
}

// row is the 1-based row of the byte at off; an offset outside the file is
// clamped to it.
func (s *source) row(off int) int {
	return s.f.Line(s.f.Pos(min(max(off, 0), len(s.blob))))
}

// extent is the first and the last row of the bytes [start, end).
func (s *source) extent(start, end int) (int, int) {
	return s.row(start), s.row(max(start, end-1))
}

// inside reports whether [start, end) is a non-empty range of the file.
func (s *source) inside(start, end int) bool {
	return 0 <= start && start < end && end <= len(s.blob)
}

// text is the bytes [start, end).
func (s *source) text(start, end int) string { return string(s.blob[start:end]) }

// mask is the file with every byte of every range replaced by a space, line
// feeds kept, split into rows. A range is taken on trust from a parser only
// after the file itself agrees: it lies inside the file and opens with what
// opens a comment (or, where the language reports them too, a literal) there.
// One that does not makes the whole answer unusable (ok false), and the caller
// reads the raw diff lines instead, which is loud.
func (s *source) mask(ranges [][2]int, opens func(rest []byte) bool) (rows []string, ok bool) {
	masked := bytes.Clone(s.blob)
	for _, r := range ranges {
		if !s.inside(r[0], r[1]) || !opens(s.blob[r[0]:r[1]]) {
			return nil, false
		}
		lo, hi := r[0], r[1]
		if c := s.blob[lo]; (c == '"' || c == '`') && hi-lo >= 2 {
			lo, hi = lo+1, hi-1 // a string literal keeps its quotes, so the line still reads as code
		}
		for k := lo; k < hi; k++ {
			if masked[k] != '\n' {
				masked[k] = ' '
			}
		}
	}
	return strings.Split(string(masked), "\n"), true
}

// opensSlashComment: a range that starts a // or /* comment (Go, TypeScript).
func opensSlashComment(rest []byte) bool {
	return bytes.HasPrefix(rest, []byte("//")) || bytes.HasPrefix(rest, []byte("/*"))
}

// opensGoMasked: a range that starts a comment or a Go string literal, an
// interpreted string ("...") or a raw string (`...`).
func opensGoMasked(rest []byte) bool {
	return opensSlashComment(rest) || (len(rest) > 0 && (rest[0] == '"' || rest[0] == '`'))
}

// opensHashComment: a range that starts a # comment (Python).
func opensHashComment(rest []byte) bool { return len(rest) > 0 && rest[0] == '#' }

// opensTSMasked: a range that starts a TypeScript comment, string, regular
// expression or template literal part. A template middle or tail part starts
// with the "}" that closes a substitution and ends with "${" or the closing
// backtick; the substitution's own tokens are separate ranges and stay code.
func opensTSMasked(rest []byte) bool {
	if opensSlashComment(rest) {
		return true
	}
	if len(rest) == 0 {
		return false
	}
	switch rest[0] {
	case '\'', '"', '`':
		return true
	case '/':
		return true // a regular expression literal; // and /* are comments above
	case '}':
		return bytes.HasSuffix(rest, []byte("${")) || bytes.HasSuffix(rest, []byte("`"))
	}
	return false
}
