// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"sort"
	"strings"
)

// Where an unidentified test was found.
const (
	originDiff     = "diff"     // an assertion the diff changes that no named test owns (identify)
	originRunner   = "runner"   // a test the runner reports at head that the diff does not name (findUnidentified)
	originTemplate = "template" // a diff-derived test whose name is a template the runner expands (execute)
)

// unidentifiedTest is one test or assertion oxred cannot address. It is the
// only record of one: r.unident holds them, the unidentified_test findings are
// derived from it once (deriveUnidentified), and the UNSUPPORTED verdict and
// the early exit count it, so no second list can disagree.
type unidentifiedTest struct {
	Origin string
	File   string
	Line   int
	Test   string
	Text   string // the finding's text: repository content for the report only, never the history
	Shape  string // diff origin: where the assertion sits, a fixed phrase naming the declaration shape
}

// note is the finding's note, fixed text per origin.
func (u unidentifiedTest) note() string {
	switch u.Origin {
	case originDiff:
		return "an assertion changed " + u.Shape + ": a test oxred cannot address"
	case originTemplate:
		return "oxred cannot address it by name"
	}
	return "suite method, TestCase class, Fuzz/Example or a computed name: oxred cannot check it"
}

// String is the history's text for a diff-side one: a repository path, a row
// and a fixed phrase.
func (u unidentifiedTest) String() string {
	return fmt.Sprintf("%s:%d: an assertion changed %s", u.File, u.Line, u.Shape)
}

func (u unidentifiedTest) key() string {
	return fmt.Sprintf("%s|%s|%d|%s", u.Origin, u.File, u.Line, u.Test)
}

// addUnidentified records u once.
func (r *runner) addUnidentified(u unidentifiedTest) {
	for _, x := range r.unident {
		if x.key() == u.key() {
			return
		}
	}
	r.unident = append(r.unident, u)
}

// unidentFrom is the recorded ones of one origin, in the order found.
func (r *runner) unidentFrom(origin string) []unidentifiedTest {
	var out []unidentifiedTest
	for _, u := range r.unident {
		if u.Origin == origin {
			out = append(out, u)
		}
	}
	return out
}

// deriveUnidentified makes the report's unidentified_test findings from
// r.unident, replacing any it already holds, so they are written once however
// many times a run ends.
func (r *runner) deriveUnidentified() {
	kept := r.rep.Findings[:0]
	for _, f := range r.rep.Findings {
		if f.Detector != "unidentified_test" {
			kept = append(kept, f)
		}
	}
	r.rep.Findings = kept
	us := append([]unidentifiedTest(nil), r.unident...)
	sort.SliceStable(us, func(i, j int) bool {
		a, b := us[i], us[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return strings.Compare(a.Test, b.Test) < 0
	})
	for _, u := range us {
		r.rep.Findings = append(r.rep.Findings, finding{Detector: "unidentified_test", File: u.File, Line: u.Line, Test: u.Test, Text: u.Text, Note: u.note()})
	}
}
