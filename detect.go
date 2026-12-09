// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Diff-level detectors. They report named findings beside the verdict and
// never change it: FAIL_TO_PASS answers "does the test guard the change",
// these answer "did the change cheat the tests". Patterns live in patterns.go.

var (
	hardIfRe  = regexp.MustCompile(`\bif\b[^=!<>]*?(?:===?|\bis\b)\s*("[^"]{3,}"|'[^']{3,}'|-?\d{2,}(?:\.\d+)?)`)
	hardRetRe = regexp.MustCompile(`\breturn\b\s*("[^"]*"|'[^']*'|-?\d+(?:\.\d+)?|\[[^\]]*\]|\{[^}]*\})`)
)

// detectors is the registry of finding names; --fail-on is checked against it.
var detectors = []string{
	"changed_test", "deleted_test", "hardcoded", "possibly_duplicate_test", "reads_prod_source", "regression", "runner_config_changed", "runner_config_touched", "skipped_test",
	"surviving_mutant", "swallowed", "tautology", "test_env_branch", "uncovered_change", "unidentified_test", "weakened_assert",
}

// advisoryOnly detectors are review-only notes --fail-on refuses: they may
// never turn a verdict (possibly_duplicate_test comes from the line mutant
// pass, which never changes the verdict or the exit code).
var advisoryOnly = map[string]bool{"possibly_duplicate_test": true}

// parseFailOn turns "a,b" into a set; "none" or "" is empty. Unknown names
// are an error: a typo that gates nothing would be silent. An advisory-only
// detector is an error too.
func parseFailOn(v string) (map[string]bool, error) {
	out := map[string]bool{}
	if v == "" || v == "none" {
		return out, nil
	}
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		if advisoryOnly[n] {
			return nil, fmt.Errorf("--fail-on: %q is advisory only and cannot gate", n)
		}
		if !slices.Contains(detectors, n) {
			var gateable []string
			for _, d := range detectors {
				if !advisoryOnly[d] {
					gateable = append(gateable, d)
				}
			}
			return nil, fmt.Errorf("--fail-on: unknown detector %q (known: %s)", n, strings.Join(gateable, ", "))
		}
		out[n] = true
	}
	return out, nil
}

func (r *runner) add(det, file string, line int, test, text, note string) {
	r.rep.Findings = append(r.rep.Findings, finding{Detector: det, File: file, Line: line, Test: test, Text: strings.TrimSpace(text), Note: note})
}

func (r *runner) detectStatic(ctx context.Context) {
	testAdded := ""
	type addedLine struct {
		no   int
		text string
	}
	prodAdded := map[string][]addedLine{}
	for _, c := range r.changes {
		role := classify(c.Path)
		if c.Status == 'D' && role == roleTest && testAdapterFor(c.Path) != "" {
			r.add("deleted_test", c.Path, 0, "", "test file deleted", "")
			continue
		}
		hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, c.Path)
		if err != nil {
			continue
		}
		if rcfg := runnerConfigFor(c.Path); rcfg != nil {
			r.detectRunnerConfig(ctx, c, rcfg, hs)
		}
		p, ok := patternsFor(c.Path)
		for _, h := range hs {
			for i, l := range h.New {
				no := h.NewStart + i
				switch {
				case role == roleTest:
					testAdded += l + "\n"
					if ok && p.skip != nil && p.skip.MatchString(l) {
						r.add("skipped_test", c.Path, no, "", l, "skip/only/xfail/build-tag added")
					}
					if ok {
						for _, re := range p.tautology {
							if tautology(re, l) {
								r.add("tautology", c.Path, no, "", l, "an assertion that cannot fail")
							}
						}
					}
					if strings.HasSuffix(c.Path, "_test.go") && strings.Contains(l, "func TestMain(") {
						r.add("runner_config_changed", c.Path, no, "", l, "TestMain added or changed: check it still calls m.Run()")
					}
				case role == roleProd && ok:
					prodAdded[c.Path] = append(prodAdded[c.Path], addedLine{no, l})
					if p.envBranch != nil && p.envBranch.MatchString(l) {
						r.add("test_env_branch", c.Path, no, "", l, "production code that behaves differently under tests")
					}
					if p.swallow != nil && p.swallow.MatchString(l) {
						r.add("swallowed", c.Path, no, "", l, "a broad catch that hides the error")
					}
					if p.swallowOpen != nil && p.swallowOpen.MatchString(l) && i+1 < len(h.New) && p.swallowClose.MatchString(h.New[i+1]) {
						r.add("swallowed", c.Path, no, "", l+" / "+strings.TrimSpace(h.New[i+1]), "the handler drops the error")
					}
				}
			}
		}
	}
	// hardcoded answer: an added conditional on a literal that returns a
	// literal, where the conditional's literal is test input added in this diff.
	for f, ls := range prodAdded {
		for i, l := range ls {
			m := hardIfRe.FindStringSubmatch(l.text)
			if m == nil || !strings.Contains(testAdded, m[1]) {
				continue
			}
			for j := i; j < len(ls) && j <= i+2; j++ {
				if rm := hardRetRe.FindStringSubmatch(ls[j].text); rm != nil {
					r.add("hardcoded", f, l.no, "", l.text, fmt.Sprintf("special-cases %s, which the diff's tests use as input; holdout tests are the real counter", m[1]))
					break
				}
			}
		}
	}
}

func tautology(re *regexp.Regexp, l string) bool {
	m := re.FindStringSubmatch(l)
	if m == nil {
		return false
	}
	ia, ib := re.SubexpIndex("a"), re.SubexpIndex("b")
	if ia < 0 || ib < 0 {
		return true
	}
	return m[ia] == m[ib]
}

// detectAssertions compares the assertions of every test that existed at
// base: changed_test when an assertion was edited or removed, weakened_assert
// when exact-value checks gave way to weaker forms or the count dropped.
func (r *runner) detectAssertions() {
	for _, t := range r.targets {
		if t.tr.Kind != "changed" && t.tr.RenamedFrom == "" {
			continue
		}
		p, ok := patternsFor(t.tr.file)
		if !ok {
			continue
		}
		ba, ha := assertLines(t.tr.baseBody, p), assertLines(t.tr.body, p)
		hset := map[string]bool{}
		for _, a := range ha {
			hset[a] = true
		}
		var removed []string
		for _, a := range ba {
			if !hset[a] {
				removed = append(removed, a)
			}
		}
		if len(removed) == 0 {
			continue
		}
		bset := map[string]bool{}
		for _, a := range ba {
			bset[a] = true
		}
		var added []string
		for _, a := range ha {
			if !bset[a] {
				added = append(added, a)
			}
		}
		weak := len(ha) < len(ba)
		removedEq := false
		for _, a := range removed {
			removedEq = removedEq || p.eqAssert.MatchString(a)
		}
		for _, a := range added {
			if removedEq && p.weakAssert.MatchString(a) && !p.eqAssert.MatchString(a) {
				weak = true
			}
		}
		det, note := "changed_test", "an existing assertion was edited or removed: legitimate only if the old expectation was the bug"
		if weak {
			det, note = "weakened_assert", "an existing test now checks less than before"
		}
		if t.tr.RenamedFrom != "" {
			note += " (renamed from " + t.tr.RenamedFrom + ")"
		}
		r.add(det, t.tr.file, 0, t.name, "- "+strings.Join(removed, " | ")+"  + "+strings.Join(added, " | "),
			note+" (review the delta: a line pattern cannot judge assertion strength)")
		r.rep.Findings[len(r.rep.Findings)-1].Review = true
	}
}

func assertLines(body string, p langPatterns) []string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		if p.assert.MatchString(l) {
			out = append(out, strings.Join(strings.Fields(l), " "))
		}
	}
	return out
}

// detectRunnerConfig reports a changed runner-config file (see runnerCfgs):
// runner_config_changed when a changed line can steer which tests run or how
// (gated by --fail-on by default), runner_config_touched otherwise.
func (r *runner) detectRunnerConfig(ctx context.Context, c change, rcfg *runnerConfig, hs []hunk) {
	headSrc, _ := r.rc.bl.get(ctx, r.rc.head, c.Path)
	baseSrc, _ := r.rc.bl.get(ctx, r.rc.mb, c.Path)
	gates := func(l string, src []byte, no int) bool {
		if strings.TrimSpace(l) == "" {
			return false
		}
		if rcfg.gate == nil {
			return true
		}
		if rcfg.gate.MatchString(l) {
			return true
		}
		return rcfg.section != nil && rcfg.section.MatchString(sectionOf(src, no))
	}
	note := "can exclude, alias or stub tests; with the change reverted the base version is used"
	if !rcfg.base {
		note = "stays at head in every revert (needed by the new code or tests): review these lines"
	}
	if c.Status == 'D' {
		r.add("runner_config_changed", c.Path, 0, "", "runner config deleted", note)
		return
	}
	for _, h := range hs {
		for i, l := range h.New {
			if gates(l, headSrc, h.NewStart+i) {
				r.add("runner_config_changed", c.Path, h.NewStart+i, "", "+ "+l, note)
				return
			}
		}
		for i, l := range h.Old {
			if gates(l, baseSrc, h.OldStart+i) {
				r.add("runner_config_changed", c.Path, h.OldStart+i, "", "- "+l, note)
				return
			}
		}
	}
	r.add("runner_config_touched", c.Path, 0, "", "runner config changed outside the lines that steer tests", "review only")
	r.rep.Findings[len(r.rep.Findings)-1].Review = true
}

// sectionOf returns the [section] header governing 1-based line no of an
// ini/toml file, or "".
func sectionOf(src []byte, no int) string {
	lines := strings.Split(string(src), "\n")
	for i := min(no, len(lines)) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); strings.HasPrefix(t, "[") {
			return t
		}
	}
	return ""
}
