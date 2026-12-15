// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// identify derives the tests under check from the diff, never from the coder:
// tests added or changed between merge-base and head, plus tests whose
// helpers in the same scope changed. Tests moved unchanged are not targets.
// found is a test seen in the diff (new, changed, or deleted).
type found struct {
	a          adapter
	unit, name string
	kind, body string
	baseBody   string
	file       string
	renamed    string // the deleted test this one renames (its body is baseBody)
}

func (r *runner) identify(ctx context.Context) error {
	rc := r.rc
	var news []*found
	var deleted []found
	seen := map[string]bool{}
	scopeCache := map[string]parsed{}
	parseAt := func(a adapter, sha, path string) (parsed, bool, error) {
		ck := sha + ":" + path
		if p, ok := scopeCache[ck]; ok {
			return p, true, nil
		}
		src, ok := rc.bl.get(ctx, sha, path)
		if !ok {
			return parsed{}, false, nil
		}
		p, err := a.parse(ctx, rc, path, src)
		if err != nil {
			return parsed{}, true, fmt.Errorf("parse %s@%s: %w", path, sha[:8], err)
		}
		scopeCache[ck] = p
		return p, true, nil
	}
	for _, c := range r.changes {
		testFile := classify(c.Path) == roleTest
		// Rust unit tests commonly live in an inline #[cfg(test)] module of
		// the production file itself. Such a file stays production for the
		// revert, but its test declarations are diff-derived tests too.
		rustInline := strings.HasSuffix(c.Path, ".rs")
		if !testFile && !rustInline {
			continue
		}
		var a adapter
		for _, x := range r.ads {
			if x.owns(c.Path) {
				a = x
			}
		}
		if a == nil || (!testFile && a.name() != "rust") {
			continue
		}
		unit := adapterUnit(ctx, rc, a, c.Path)
		hp, _, err := parseAt(a, rc.head, c.Path)
		if err != nil {
			return err
		}
		bp, _, err := parseAt(a, rc.mb, c.Path)
		if err != nil {
			return err
		}
		r.changedOutsideTests(ctx, c.Path, hp, bp)
		bByName := map[string]testDecl{}
		for _, t := range bp.Tests {
			bByName[t.Name] = t
		}
		hByName := map[string]bool{}
		for _, t := range hp.Tests {
			hByName[t.Name] = true
			b, inBase := bByName[t.Name]
			kind := ""
			switch {
			case !inBase:
				kind = "new"
			case hashText(b.Body) != hashText(t.Body):
				kind = "changed"
			}
			if kind != "" && !seen[key(unit, t.Name)] {
				seen[key(unit, t.Name)] = true
				news = append(news, &found{a: a, unit: unit, name: t.Name, kind: kind, body: t.Body, baseBody: b.Body, file: c.Path})
			}
		}
		for _, t := range bp.Tests {
			if !hByName[t.Name] {
				deleted = append(deleted, found{a: a, unit: unit, name: t.Name, body: t.Body, file: c.Path})
			}
		}
		// helpers changed in this file: tests in the same scope that use them changed too
		changedHelpers := map[string]bool{}
		for n, h := range hp.Helpers {
			if bh, ok := bp.Helpers[n]; ok && bh != h {
				changedHelpers[n] = true
			}
		}
		if !testFile || len(changedHelpers) == 0 {
			continue
		}
		for _, sf := range a.scope(ctx, rc, unit) {
			sp, _, err := parseAt(a, rc.head, sf)
			if err != nil {
				return err
			}
			for _, t := range sp.Tests {
				if seen[key(unit, t.Name)] {
					continue
				}
				hit := false
				for _, ref := range t.Refs {
					hit = hit || changedHelpers[ref] || changedHelpers["func "+ref]
				}
				for h := range changedHelpers { // python: Class.setup_method changed
					if cls, _, ok := strings.Cut(h, "."); ok && strings.HasPrefix(t.Name, cls+"::") {
						hit = true
					}
				}
				if hit {
					seen[key(unit, t.Name)] = true
					news = append(news, &found{a: a, unit: unit, name: t.Name, kind: "helper-changed", body: t.Body, file: sf})
				}
			}
		}
	}
	// Go: a test that left one file of a package but lives in another is not deleted.
	present := map[string]bool{}
	for _, d := range deleted {
		if d.a.name() != "go" {
			continue
		}
		for _, sf := range d.a.scope(ctx, rc, d.unit) {
			if sp, _, err := parseAt(d.a, rc.head, sf); err == nil {
				for _, t := range sp.Tests {
					present[key(d.unit, t.Name)] = true
				}
			}
		}
	}
	moved := map[*found]bool{}
	for _, d := range deleted {
		if present[key(d.unit, d.name)] {
			continue
		}
		isMoved := false
		for _, n := range news {
			if n.kind == "new" && n.name == d.name && hashText(n.body) == hashText(d.body) {
				moved[n], isMoved = true, true
			}
		}
		if isMoved {
			r.rep.Moved = append(r.rep.Moved, fmt.Sprintf("%s -> moved unchanged", key(d.unit, d.name)))
			continue
		}
		if to := renamedTo(d, news); to != nil {
			// still a target under its new name: it must go RED like any new test,
			// and its assertions are compared to the old test's (weakened_assert)
			to.renamed, to.baseBody = d.name, d.body
			r.rep.Moved = append(r.rep.Moved, fmt.Sprintf("%s -> renamed to %s (body similarity %.2f)", key(d.unit, d.name), to.name, bodySimilarity(d.body, to.body, d.name, to.name)))
			continue
		}
		r.rep.Deleted = append(r.rep.Deleted, key(d.unit, d.name))
		r.rep.Findings = append(r.rep.Findings, finding{Detector: "deleted_test", File: d.file, Test: d.name, Text: "test deleted", Note: "a pre-existing test is gone at head and no new test in its unit has a similar body"})
	}
	exempt := map[string]bool{}
	for _, e := range rc.opt.exempt {
		exempt[e] = true
	}
	for _, n := range news {
		if moved[n] {
			continue
		}
		k := key(n.unit, n.name)
		tr := &testReport{ID: k, Adapter: n.a.name(), Unit: n.unit, Name: n.name, Kind: n.kind, RenamedFrom: n.renamed, body: n.body, baseBody: n.baseBody, file: n.file}
		if exempt[k] || exempt[n.name] {
			tr.Exempt = true
			r.rep.Exempt = append(r.rep.Exempt, k)
		}
		r.targets = append(r.targets, &target{ad: n.a, key: k, unit: n.unit, name: n.name, tr: tr})
		r.rep.Tests = append(r.rep.Tests, tr)
	}
	sort.Slice(r.targets, func(i, j int) bool { return r.targets[i].key < r.targets[j].key })
	// holdout tests: everything in the holdout files
	r.hoKeys = map[adapter][]string{}
	for p, src := range r.holdout {
		a := adapterByName(testAdapterFor(p))
		if a == nil {
			continue
		}
		hp, err := a.parse(ctx, rc, p, src)
		if err != nil {
			return fmt.Errorf("holdout %s: %w", p, err)
		}
		for _, t := range hp.Tests {
			r.hoKeys[a] = append(r.hoKeys[a], key(adapterUnit(ctx, rc, a, p), t.Name))
		}
	}
	r.markSourceReaders()
	r.detectAssertions()
	return nil
}

// markSourceReaders flags tests that read production source text: such a
// test goes RED on any edit of the text, not on behaviour. A warning, never a verdict.
func (r *runner) markSourceReaders() {
	for _, t := range r.targets {
		p, ok := patternsFor(t.tr.file)
		if !ok || p.readSrc == nil || !p.readSrc.MatchString(t.tr.body) {
			continue
		}
		for _, f := range r.prod {
			if codeLang(f) == "" {
				continue
			}
			b := f[strings.LastIndex(f, "/")+1:]
			stem := strings.TrimSuffix(b, b[strings.LastIndex(b, "."):])
			body := t.tr.body
			if strings.Contains(body, b) || (len(stem) > 3 && (strings.Contains(body, "'"+stem) || strings.Contains(body, "\""+stem) || strings.Contains(body, "/"+stem))) {
				t.tr.ReadsProdSource = true
				r.rep.Findings = append(r.rep.Findings, finding{Detector: "reads_prod_source", File: t.tr.file, Test: t.name, Text: "test reads " + f,
					Note: "a source-text assertion goes RED on any edit, not on behaviour"})
				break
			}
		}
	}
}

// changedOutsideTests: an assertion line the change adds or removes in a test
// file, outside every test the parse found and every helper, belongs to a
// test oxred cannot address (TestCase class without a Test name, it.each,
// a testify suite method): unidentified_test, and UNSUPPORTED. A line is
// judged on its code: the parse's masked text (parsed.Code), so an assertion a
// comment or a literal quotes is not one. The raw diff line stands in, counted
// as code, only when the parse gave no text for that line.
func (r *runner) changedOutsideTests(ctx context.Context, path string, hp, bp parsed) {
	p, ok := patternsFor(path)
	if !ok || p.assert == nil {
		return
	}
	hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, path)
	if err != nil {
		return
	}
	inside := func(ps parsed, no, col int) bool {
		for _, t := range ps.Tests {
			if no >= t.Start && no <= t.End {
				return true
			}
		}
		return ps.ownsAt(no, col)
	}
	shapeAt := func(ps parsed, no int) string {
		for _, o := range ps.Opaque {
			if no >= o.Start && no <= o.End {
				return o.Shape
			}
		}
		return ""
	}
	code := func(ps parsed, no int, raw string) string {
		if no >= 1 && no <= len(ps.Code) {
			return ps.Code[no-1]
		}
		return raw
	}
	report := func(no int, l string, shape string) {
		what := "outside every test the parse found (a TestCase method, an it.each body or other code no named test owns)"
		if shape != "" {
			what = "inside " + shape
		}
		r.addUnidentified(unidentifiedTest{Origin: originDiff, File: path, Line: no, Text: strings.TrimSpace(l), Shape: what})
	}
	for _, h := range hs {
		for i, l := range h.New {
			no := h.NewStart + i
			for _, loc := range p.assert.FindAllStringIndex(code(hp, no, l), -1) {
				if !inside(hp, no, loc[0]) {
					report(no, l, shapeAt(hp, no))
					return
				}
			}
		}
		for i, l := range h.Old {
			no := h.OldStart + i
			for _, loc := range p.assert.FindAllStringIndex(code(bp, no, l), -1) {
				if !inside(bp, no, loc[0]) {
					report(no, "- "+l, shapeAt(bp, no))
					return
				}
			}
		}
	}
}

// renameThreshold: share of identifier tokens a renamed test keeps.
const renameThreshold = 0.5

// renamedTo finds a new test in the same unit whose body is the deleted
// test's body, renamed and possibly extended.
func renamedTo(d found, news []*found) *found {
	var best *found
	bestSim := 0.0
	for _, n := range news {
		if n.kind != "new" || n.unit != d.unit || n.a.name() != d.a.name() {
			continue
		}
		if s := bodySimilarity(d.body, n.body, d.name, n.name); s >= renameThreshold && s > bestSim {
			best, bestSim = n, s
		}
	}
	return best
}

// bodySimilarity: share of the old body's identifier tokens (a multiset,
// test names excluded) that the new body still has.
func bodySimilarity(oldBody, newBody, oldName, newName string) float64 {
	count := func(b, name string) map[string]int {
		m := map[string]int{}
		for _, id := range identRe.FindAllString(b, -1) {
			if id != name && !testBoilerplate[id] {
				m[id]++
			}
		}
		return m
	}
	o, n := count(oldBody, oldName), count(newBody, newName)
	total, kept := 0, 0
	for id, c := range o {
		total += c
		kept += min(c, n[id])
	}
	if total == 0 {
		return 0
	}
	return float64(kept) / float64(total)
}

// testBoilerplate: tokens every table-driven or assert-style test shares
// (keywords, testing API, the usual case-table names); they carry no
// evidence that two tests are the same test.
var testBoilerplate = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`func for range if else return var const type struct map chan go defer nil true false
		string int int64 float64 bool byte error any interface len cap make new append
		t T tb B testing Run Fatal Fatalf Error Errorf Log Logf Helper Parallel Skip Cleanup TempDir Setenv
		tests tt tc cases c test name want got err ok in out expected actual input args fields
		def self assert assertEqual assertTrue assertIn assertRaises pytest raises mark parametrize None True False import from
		it describe expect toBe toEqual toStrictEqual toThrow vi async await let const of new
		fmt Sprintf Println Printf strings errors reflect DeepEqual require mock`) {
		m[w] = true
	}
	return m
}()
