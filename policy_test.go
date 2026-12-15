// SPDX-License-Identifier: Apache-2.0

package main

// Policy-stage tests on throwaway fixtures. Every rule kind has a fixture
// that goes RED by assertion when its check is reverted (the failing case
// asserts the failure), plus the cross-cutting rules: the config comes from
// the base commit (a head-only config is ignored, a head relaxation does not
// count), the exempt marker skips its rule, and no config changes nothing in
// the output. The fixtures carry no test files, so the run ends at the
// NO_TESTS early return without executing a runner; the two verdict tests
// use real RED/NOT_RED fixtures.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pairedPolicy = `[[rules]]
id = "sw-bump"
kind = "paired"
when = "web/**"
then = "sw.js"
then_line = "CACHE_VERSION"
exempt = "[no-sw-bump]"
`

// policyRuleOf returns the one policy result of a run, failing the test
// otherwise.
func policyRuleOf(t *testing.T, r *report, id string) policyResult {
	t.Helper()
	for _, p := range r.Policy {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no policy result %q in %+v", id, r.Policy)
	return policyResult{}
}

func TestPolicyPairedRule(t *testing.T) {
	// Violation: a web file changes, sw.js does not. Reverting the paired
	// check (always ok) fails this fixture by assertion.
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
	})
	r := f.run()
	if r.PolicyOK == nil || *r.PolicyOK {
		t.Errorf("policy_ok %v, want false", r.PolicyOK)
	}
	p := policyRuleOf(t, r, "sw-bump")
	if p.OK {
		t.Errorf("paired rule passed although sw.js did not change: %+v", p)
	}
	if !contains(p.Files, "web/app.js") {
		t.Errorf("files %v, want web/app.js", p.Files)
	}
	if p.ExemptHint != "[no-sw-bump]" {
		t.Errorf("exempt_hint %q, want [no-sw-bump]", p.ExemptHint)
	}
	if r.Verdict != "NO_TESTS" {
		t.Errorf("verdict %s, want NO_TESTS", r.Verdict)
	}

	// then_line: sw.js changes but adds no line matching the regex.
	f2 := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n// tail\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
		"sw.js":      "const CACHE_VERSION = 1\n// edited tail\n",
	})
	p2 := policyRuleOf(t, f2.run(), "sw-bump")
	if p2.OK || !strings.Contains(p2.Message, "CACHE_VERSION") {
		t.Errorf("then_line not enforced: %+v", p2)
	}

	// Passing: sw.js changes with an added CACHE_VERSION line.
	f3 := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
		"sw.js":      "const CACHE_VERSION = 2\n",
	})
	r3 := f3.run()
	if r3.PolicyOK == nil || !*r3.PolicyOK {
		t.Errorf("policy_ok %v, want true", r3.PolicyOK)
	}
	if p3 := policyRuleOf(t, r3, "sw-bump"); !p3.OK {
		t.Errorf("paired rule failed although sw.js bumped CACHE_VERSION: %+v", p3)
	}
}

func TestPolicyTitleRule(t *testing.T) {
	cfg := "[[rules]]\nid = \"title-marker\"\nkind = \"title\"\npattern = \"^feat.*: .+\"\n"
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": cfg,
		"a.txt":              "x\n",
	}, map[string]string{"a.txt": "y\n"})

	// Mismatching title fails; reverting the title check fails this by
	// assertion.
	r := runFixturePR(t, f, "chore: plain title")
	p := policyRuleOf(t, r, "title-marker")
	if p.OK || !strings.Contains(p.Message, "does not match") {
		t.Errorf("title rule passed on a mismatching title: %+v", p)
	}
	// Matching title passes.
	if p := policyRuleOf(t, runFixturePR(t, f, "feat: something"), "title-marker"); !p.OK {
		t.Errorf("title rule failed on a matching title: %+v", p)
	}
	// No title at all (--base/--head): skipped, not failed.
	p = policyRuleOf(t, f.run(), "title-marker")
	if !p.OK || !strings.Contains(p.Message, "skipped") {
		t.Errorf("title rule without a title: %+v, want a skip", p)
	}
	// --title gives a --base/--head run (the Action, recheck) its title.
	if p := policyRuleOf(t, f.run("--title", "chore: plain title"), "title-marker"); p.OK {
		t.Errorf("--title did not reach the title rule: %+v", p)
	}
	if p := policyRuleOf(t, f.run("--title", "feat: something"), "title-marker"); !p.OK {
		t.Errorf("title rule failed on a matching --title: %+v", p)
	}

	// with when: the rule applies only when the globs changed.
	fw := newFixture(t, map[string]string{
		".oxred/policy.toml": "[[rules]]\nid = \"web-title\"\nkind = \"title\"\nwhen = \"web/**\"\npattern = \"^feat\"\n",
		"a.txt":              "x\n",
	}, map[string]string{"a.txt": "y\n"})
	p = policyRuleOf(t, runFixturePR(t, fw, "chore: plain"), "web-title")
	if !p.OK || !strings.Contains(p.Message, "does not apply") {
		t.Errorf("title rule with an unmatched when: %+v, want a skip", p)
	}
}

func TestPolicyExemptMarker(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
	})
	// The violation with the marker in the title: the rule is skipped.
	r := runFixturePR(t, f, "fix: web change [no-sw-bump]")
	p := policyRuleOf(t, r, "sw-bump")
	if !p.OK || !strings.Contains(p.Message, "exempted") {
		t.Errorf("exempt marker did not skip the rule: %+v", p)
	}
	if r.PolicyOK == nil || !*r.PolicyOK {
		t.Errorf("policy_ok %v, want true", r.PolicyOK)
	}
	// --title gives a --base/--head run the same marker.
	if p := policyRuleOf(t, f.run("--title", "fix: web change [no-sw-bump]"), "sw-bump"); !p.OK {
		t.Errorf("--title with the marker did not exempt the rule: %+v", p)
	}
	// The same run without the marker still fails (see TestPolicyPairedRule).
	if p := policyRuleOf(t, runFixturePR(t, f, "fix: web change"), "sw-bump"); p.OK {
		t.Errorf("rule passed without the marker: %+v", p)
	}
}

func TestPolicyNewFileRule(t *testing.T) {
	cfg := `[[rules]]
id = "docs-index"
kind = "new_file"
when = "docs/**"
then = "docs/INDEX.md"
front_matter = ["title", "updated"]
`
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": cfg,
		"docs/INDEX.md":      "# Index\n",
	}, map[string]string{
		"docs/plan.md": "# Plan\n\nno front matter here\n",
	})
	// Added doc without the INDEX change and without front matter: fails on
	// both counts.
	p := policyRuleOf(t, f.run(), "docs-index")
	if p.OK {
		t.Errorf("new_file rule passed: %+v", p)
	}
	if !contains(p.Files, "docs/plan.md") {
		t.Errorf("files %v, want docs/plan.md", p.Files)
	}
	if !strings.Contains(p.Message, "title") || !strings.Contains(p.Message, "updated") || !strings.Contains(p.Message, "docs/INDEX.md") {
		t.Errorf("message lacks the missing keys or the INDEX requirement: %q", p.Message)
	}

	// Each requirement alone fails the rule. then: front matter complete, INDEX.md untouched.
	withFM := "---\ntitle: Plan\nupdated: 2026-12-09\n---\n\n# Plan\n"
	fThen := newFixture(t, map[string]string{
		".oxred/policy.toml": cfg,
		"docs/INDEX.md":      "# Index\n",
	}, map[string]string{"docs/plan.md": withFM})
	p = policyRuleOf(t, fThen.run(), "docs-index")
	if p.OK || !contains(p.Files, "docs/plan.md") || !strings.Contains(p.Message, "docs/INDEX.md") {
		t.Errorf("new_file rule ignored the missing then file: %+v", p)
	}
	// front_matter: INDEX.md changes, the new file has no front matter.
	fFM := newFixture(t, map[string]string{
		".oxred/policy.toml": cfg,
		"docs/INDEX.md":      "# Index\n",
	}, map[string]string{
		"docs/INDEX.md": "# Index\n- plan\n",
		"docs/plan.md":  "# Plan\n",
	})
	p = policyRuleOf(t, fFM.run(), "docs-index")
	if p.OK || !strings.Contains(p.Message, "front-matter") {
		t.Errorf("new_file rule ignored the missing front matter: %+v", p)
	}

	// Passing: INDEX.md changes and the new file carries both keys.
	f2 := newFixture(t, map[string]string{
		".oxred/policy.toml": cfg,
		"docs/INDEX.md":      "# Index\n",
	}, map[string]string{
		"docs/INDEX.md": "# Index\n- plan\n",
		"docs/plan.md":  "---\ntitle: Plan\nupdated: 2026-12-09\n---\n\n# Plan\n",
	})
	if p := policyRuleOf(t, f2.run(), "docs-index"); !p.OK {
		t.Errorf("new_file rule failed on a compliant change: %+v", p)
	}
}

// fxFile is one file of the mode fixtures: content plus the mode it is
// committed with.
type fxFile struct {
	content string
	mode    os.FileMode
	gone    bool // delete the file (a rename's source)
}

// newModeFixture is newFixture with per-file modes (git records the
// executable bit from them).
func newModeFixture(t *testing.T, base, head map[string]fxFile) *fixture {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	write := func(files map[string]fxFile) {
		for p, c := range files {
			full := filepath.Join(dir, p)
			if c.gone {
				os.Remove(full)
				continue
			}
			os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(c.content), c.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(full, c.mode); err != nil {
				t.Fatal(err)
			}
		}
		gitT(t, dir, "add", "-A")
		gitT(t, dir, "commit", "-q", "-m", "c", "--allow-empty")
	}
	write(base)
	b := gitT(t, dir, "rev-parse", "HEAD")
	write(head)
	return &fixture{t: t, dir: dir, base: b}
}

func TestPolicyModeRule(t *testing.T) {
	cfg := "[[rules]]\nid = \"keep-exec\"\nkind = \"mode\"\nwhen = \"scripts/**\"\n"
	base := map[string]fxFile{
		".oxred/policy.toml": {content: cfg, mode: 0o644},
		"scripts/deploy.sh":  {content: "#!/bin/sh\necho v1\n", mode: 0o755},
	}
	// Losing the executable bit fails; reverting the mode check fails this
	// fixture by assertion.
	f := newModeFixture(t, base, map[string]fxFile{
		"scripts/deploy.sh": {content: "#!/bin/sh\necho v2\n", mode: 0o644},
	})
	p := policyRuleOf(t, f.run(), "keep-exec")
	if p.OK {
		t.Errorf("mode rule passed although the exec bit was lost: %+v", p)
	}
	if !contains(p.Files, "scripts/deploy.sh") {
		t.Errorf("files %v, want scripts/deploy.sh", p.Files)
	}

	// Content change with the mode kept passes.
	f2 := newModeFixture(t, base, map[string]fxFile{
		"scripts/deploy.sh": {content: "#!/bin/sh\necho v2\n", mode: 0o755},
	})
	if p := policyRuleOf(t, f2.run(), "keep-exec"); !p.OK {
		t.Errorf("mode rule failed on a kept exec bit: %+v", p)
	}

	// The when globs scope the rule: an exec bit lost outside scripts/ does
	// not trip it.
	f3 := newModeFixture(t, map[string]fxFile{
		".oxred/policy.toml": {content: cfg, mode: 0o644},
		"scripts/deploy.sh":  {content: "#!/bin/sh\necho v1\n", mode: 0o755},
		"tools/run.sh":       {content: "#!/bin/sh\necho v1\n", mode: 0o755},
	}, map[string]fxFile{
		"tools/run.sh": {content: "#!/bin/sh\necho v2\n", mode: 0o644},
	})
	if p := policyRuleOf(t, f3.run(), "keep-exec"); !p.OK {
		t.Errorf("mode rule tripped outside the when globs: %+v", p)
	}

	// A rename that drops the executable bit is a loss at the destination
	// path; the same rename keeping the bit passes.
	f4 := newModeFixture(t, base, map[string]fxFile{
		"scripts/deploy.sh":  {gone: true},
		"scripts/release.sh": {content: "#!/bin/sh\necho v1\n", mode: 0o644},
	})
	p = policyRuleOf(t, f4.run(), "keep-exec")
	if p.OK || !contains(p.Files, "scripts/release.sh") {
		t.Errorf("mode rule missed a rename that lost the exec bit: %+v", p)
	}
	f5 := newModeFixture(t, base, map[string]fxFile{
		"scripts/deploy.sh":  {gone: true},
		"scripts/release.sh": {content: "#!/bin/sh\necho v1\n", mode: 0o755},
	})
	if p := policyRuleOf(t, f5.run(), "keep-exec"); !p.OK {
		t.Errorf("mode rule failed on a rename that kept the exec bit: %+v", p)
	}
}

// The config is read from the base commit, never the head: a head-only config
// is ignored, and a head that relaxes or deletes the base's config does not
// count.
func TestPolicyConfigFromBaseNotHead(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		// The head deletes the policy file: the base's rules still apply.
		".oxred/policy.toml": "\x00",
		"web/app.js":         "console.log(2)\n",
	})
	if p := policyRuleOf(t, f.run(), "sw-bump"); p.OK {
		t.Errorf("a head-deleted policy file skipped the rule: %+v", p)
	}

	// A config that exists only at the head: the stage is skipped, and
	// nothing in the output changes.
	f2 := newFixture(t, map[string]string{
		"web/app.js": "console.log(1)\n",
	}, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(2)\n",
	})
	r2 := f2.run()
	if r2.Policy != nil || r2.PolicyOK != nil {
		t.Errorf("a head-only config changed the output: policy %+v policy_ok %v", r2.Policy, r2.PolicyOK)
	}
}

// No config at the base: the stage is skipped and the output is exactly what
// a run without the feature gives.
func TestPolicyNoConfigChangesNothing(t *testing.T) {
	f := newFixture(t, map[string]string{
		"a.txt": "x\n",
	}, map[string]string{
		"a.txt": "y\n",
	})
	r := f.run()
	if r.Policy != nil || r.PolicyOK != nil {
		t.Errorf("no config but policy output: %+v %v", r.Policy, r.PolicyOK)
	}
	if r.Verdict != "NO_TESTS" || r.ExitCode != exitCodes["NO_TESTS"] {
		t.Errorf("verdict %s exit %d, want NO_TESTS %d", r.Verdict, r.ExitCode, exitCodes["NO_TESTS"])
	}
	// Positive control, so the no-config assertions above cannot pass for a
	// stage that never runs: the same change with a rule declared at base
	// does report a policy section.
	fc := newFixture(t, map[string]string{
		".oxred/policy.toml": "[[rules]]\nid = \"keep-exec\"\nkind = \"mode\"\n",
		"a.txt":              "x\n",
	}, map[string]string{"a.txt": "y\n"})
	if rc := fc.run(); len(rc.Policy) != 1 || rc.PolicyOK == nil || !*rc.PolicyOK {
		t.Errorf("a declared rule produced no passing policy section: %+v %v", rc.Policy, rc.PolicyOK)
	}
	// A config file with no rules behaves like no file.
	f2 := newFixture(t, map[string]string{
		".oxred/policy.toml": "# nothing declared\n",
		"a.txt":              "x\n",
	}, map[string]string{"a.txt": "y\n"})
	r2 := f2.run()
	if r2.Policy != nil || r2.PolicyOK != nil {
		t.Errorf("an empty ruleset changed the output: %+v %v", r2.Policy, r2.PolicyOK)
	}
}

// A failed rule turns a RED run into POLICY_FAIL (exit 22); a passing rule
// leaves the RED verdict and exit 0 alone.
func TestPolicyFailVerdict(t *testing.T) {
	base := map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"go.mod":             goMod,
		"m.go":               "package fx\n\nfunc Abs(x int) int { return x }\n",
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}
	head := map[string]string{
		"m.go":       "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"m_test.go":  "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
		"web/app.js": "console.log(2)\n",
	}
	f := newFixture(t, base, head)
	r := f.run()
	if r.Verdict != "POLICY_FAIL" || r.ExitCode != 22 {
		t.Errorf("verdict %s exit %d, want POLICY_FAIL 22 (%s)", r.Verdict, r.ExitCode, r.Reason)
	}
	if r.PolicyOK == nil || *r.PolicyOK {
		t.Errorf("policy_ok %v, want false", r.PolicyOK)
	}
	if !strings.Contains(r.Reason, "sw-bump") {
		t.Errorf("reason lacks the failed rule id: %q", r.Reason)
	}

	// The same change with the paired part satisfied stays RED.
	f2 := newFixture(t, base, map[string]string{
		"m.go":       head["m.go"],
		"m_test.go":  head["m_test.go"],
		"web/app.js": head["web/app.js"],
		"sw.js":      "const CACHE_VERSION = 2\n",
	})
	r2 := f2.run()
	if r2.Verdict != "RED" || r2.ExitCode != 0 {
		t.Errorf("verdict %s exit %d, want RED 0 (%s)", r2.Verdict, r2.ExitCode, r2.Reason)
	}
	if r2.PolicyOK == nil || !*r2.PolicyOK {
		t.Errorf("policy_ok %v, want true", r2.PolicyOK)
	}
}

// POLICY_FAIL must not hide a worse test verdict: a NOT_RED run keeps its
// verdict and exit code and carries policy_ok: false.
func TestPolicyKeepsOtherVerdict(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"go.mod":             goMod,
		"m.go":               "package fx\n\nfunc Handle(s string) string { return s }\n",
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"m.go":       "package fx\n\nimport \"strings\"\n\nfunc clean(s string) string { return strings.TrimSpace(s) }\n\nfunc Handle(s string) string { return clean(s) }\n",
		"m_test.go":  "package fx\n\nimport \"testing\"\n\nfunc TestClean(t *testing.T) {\n\tif clean(\" a \") != \"a\" {\n\t\tt.Fatal(\"clean\")\n\t}\n}\n",
		"web/app.js": "console.log(2)\n",
	})
	r := f.run()
	if r.Verdict != "NOT_RED" || r.ExitCode != exitCodes["NOT_RED"] {
		t.Errorf("verdict %s exit %d, want NOT_RED %d (%s)", r.Verdict, r.ExitCode, exitCodes["NOT_RED"], r.Reason)
	}
	if r.PolicyOK == nil || *r.PolicyOK {
		t.Errorf("policy_ok %v, want false", r.PolicyOK)
	}
}

// A config that cannot be parsed is a run error, not a silent skip.
func TestPolicyBadConfigIsError(t *testing.T) {
	for name, cfg := range map[string]string{
		"unknown kind": "[[rules]]\nid = \"x\"\nkind = \"bogus\"\n",
		"missing id":   "[[rules]]\nkind = \"mode\"\n",
		"bad regex":    "[[rules]]\nid = \"x\"\nkind = \"title\"\npattern = \"([\"\n",
		"bad toml":     "[[rules\nid = \"x\"\n",
		// A misspelled table or field is an error, never "no rules".
		"misspelled table": "[[rule]]\nid = \"x\"\nkind = \"mode\"\n",
		"misspelled field": "[[rules]]\nid = \"x\"\nkind = \"paired\"\nwhen = \"a\"\nthen = \"b\"\nthenline = \"c\"\n",
	} {
		f := newFixture(t, map[string]string{".oxred/policy.toml": cfg, "a.txt": "x\n"}, map[string]string{"a.txt": "y\n"})
		r := f.run()
		if r.Verdict != "ERROR" || r.ExitCode != exitCodes["ERROR"] {
			t.Errorf("%s: verdict %s exit %d, want ERROR %d", name, r.Verdict, r.ExitCode, exitCodes["ERROR"])
		}
		if !strings.Contains(r.Error, policyConfigPath) {
			t.Errorf("%s: error %q does not name %s", name, r.Error, policyConfigPath)
		}
	}
}

// The history records the failed-rule count and `oxred stats` sums it, so
// policy failures are countable even on a kept verdict.
func TestPolicyHistoryAndStats(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
	})
	f.run("--history", h)
	recs, bad, err := readHistory(h)
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("records=%d bad=%d err=%v", len(recs), bad, err)
	}
	if recs[0].PolicyFailures != 1 {
		t.Errorf("policy_failures %d, want 1 (%+v)", recs[0].PolicyFailures, recs[0])
	}
	s := computeStats(recs, time.Time{}, "", "")
	if s.PolicyFailures != 1 {
		t.Errorf("stats policy_failures %d, want 1", s.PolicyFailures)
	}
}

func TestPolicyConfigParse(t *testing.T) {
	// A bare string and an array both parse; the compiled forms are ready.
	cfg, err := parsePolicyConfig([]byte(pairedPolicy))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules) != 1 || len(cfg.Rules[0].When) != 1 || cfg.Rules[0].When[0] != "web/**" {
		t.Errorf("string globs: %+v", cfg.Rules)
	}
	if cfg.Rules[0].thenLineRe == nil {
		t.Error("then_line not compiled")
	}
	cfg, err = parsePolicyConfig([]byte("[[rules]]\nid = \"x\"\nkind = \"paired\"\nwhen = [\"a/**\", \"b\"]\nthen = [\"c\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules[0].When) != 2 || cfg.Rules[0].When[1] != "b" {
		t.Errorf("array globs: %+v", cfg.Rules[0].When)
	}
	for name, src := range map[string]string{
		"no id":                               "[[rules]]\nkind = \"mode\"\n",
		"duplicate":                           "[[rules]]\nid = \"x\"\nkind = \"mode\"\n[[rules]]\nid = \"x\"\nkind = \"mode\"\n",
		"paired w/out then":                   "[[rules]]\nid = \"x\"\nkind = \"paired\"\nwhen = \"a\"\n",
		"title w/out pattern":                 "[[rules]]\nid = \"x\"\nkind = \"title\"\n",
		"new_file w/out then or front_matter": "[[rules]]\nid = \"x\"\nkind = \"new_file\"\nwhen = \"a\"\n",
		"unknown kind":                        "[[rules]]\nid = \"x\"\nkind = \"lint\"\n",
		"bad glob":                            "[[rules]]\nid = \"x\"\nkind = \"mode\"\nwhen = \"a[\"\n",
		// a field the kind does not read would do nothing
		"then_line on new_file": "[[rules]]\nid = \"x\"\nkind = \"new_file\"\nthen = \"a\"\nthen_line = \"b\"\n",
		"pattern on paired":     "[[rules]]\nid = \"x\"\nkind = \"paired\"\nthen = \"a\"\npattern = \"b\"\n",
		"then on mode":          "[[rules]]\nid = \"x\"\nkind = \"mode\"\nthen = \"a\"\n",
		"front_matter on title": "[[rules]]\nid = \"x\"\nkind = \"title\"\npattern = \"a\"\nfront_matter = [\"k\"]\n",
	} {
		if _, err := parsePolicyConfig([]byte(src)); err == nil {
			t.Errorf("%s: parsed, want an error", name)
		}
	}
}

// runFixturePR runs the fixture through --pr with a gh stub that answers
// with the fixture's base and head commits and the given title.
func runFixturePR(t *testing.T, f *fixture, title string) *report {
	t.Helper()
	ghDir := t.TempDir()
	titleJSON, err := json.Marshal(title)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"base=$(git rev-parse HEAD~1)\n" +
		"head=$(git rev-parse HEAD)\n" +
		"if [ \"$1\" = api ]; then printf '{\"ref\":\"refs/heads/main\",\"object\":{\"sha\":\"%s\"}}\\n' \"$base\"; exit 0; fi\n" +
		fmt.Sprintf("printf '{\"baseRefName\":\"main\",\"baseRefOid\":\"%%s\",\"headRefOid\":\"%%s\",\"url\":\"https://github.com/o/r/pull/1\",\"title\":%s}\\n' \"$base\" \"$head\"\n", titleJSON)
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out := filepath.Join(t.TempDir(), "r.json")
	args := []string{"--repo", f.dir, "--pr", "1", "--json", out, "--timeout", "3m"}
	var stderr bytes.Buffer
	code := realMain(args, &bytes.Buffer{}, &stderr)
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("no JSON (exit %d): %s", code, stderr.String())
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != code {
		t.Fatalf("exit %d but JSON says %d", code, r.ExitCode)
	}
	return &r
}

// A config key the schema does not know is a parse error, so a typo cannot
// silently disable the policy; a comment-only config stays valid.
func TestPolicyConfigRejectsUnknownKeys(t *testing.T) {
	for name, src := range map[string]string{
		"misspelled table": "[[rule]]\nid = \"x\"\nkind = \"mode\"\n",
		"misspelled field": "[[rules]]\nid = \"x\"\nkind = \"mode\"\nwehn = \"a\"\n",
		"top-level key":    "version = 1\n",
	} {
		if _, err := parsePolicyConfig([]byte(src)); err == nil || !strings.Contains(err.Error(), "unknown key") {
			t.Errorf("%s: err %v, want an unknown-key error", name, err)
		}
	}
	if cfg, err := parsePolicyConfig([]byte("# no rules yet\n")); err != nil || len(cfg.Rules) != 0 {
		t.Errorf("comment-only config: %+v %v, want valid and empty", cfg, err)
	}
}

func TestFrontMatterKeys(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		want []string // nil: no keys at all
	}{
		"plain":                  {"---\ntitle: A\nupdated: 1\n---\nbody: x\n", []string{"title", "updated"}},
		"no closing line":        {"---\ntitle: A\nupdated: 1\n", nil},
		"no block":               {"# A\ntitle: A\n", nil},
		"nested keys":            {"---\ntitle: A\nmeta:\n  updated: 1\n---\n", []string{"title", "meta"}},
		"block scalar":           {"---\ntitle: |\n  updated: not a key\n---\n", []string{"title"}},
		"quoted keys":            {"---\n\"title\": A\n'updated': 1\n---\n", []string{"title", "updated"}},
		"list and comment":       {"---\n# updated: 1\ntags:\n- updated: 2\n---\n", []string{"tags"}},
		"no space after colon":   {"---\nowner:alice\n---\n", nil},               // a scalar, not a mapping
		"invalid yaml":           {"---\ntitle: [Draft\nupdated: 1\n---\n", nil}, // does not parse
		"tab after colon":        {"---\ntitle:\tDraft\n---\n", []string{"title"}},
		"explicit end then junk": {"---\ntitle: A\n...\n: [junk\n---\n", nil},
		"two documents":          {"---\ntitle: A\n---\nupdated: 1\n---\n", []string{"title"}}, // the first closing --- ends the block
		"not a mapping":          {"---\n- a\n- b\n---\n", nil},
		"empty value":            {"---\ntitle: A\ntags:\n---\n", []string{"title", "tags"}},
		"crlf":                   {"---\r\ntitle: A\r\n---\r\n", []string{"title"}},
	} {
		got := frontMatterKeys([]byte(c.src))
		if c.want == nil && got != nil {
			t.Errorf("%s: keys %v, want none", name, got)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: keys %v, want %v", name, got, c.want)
			continue
		}
		for _, k := range c.want {
			if !got[k] {
				t.Errorf("%s: keys %v, want %v", name, got, c.want)
			}
		}
	}
}

// then_line reads the built-in unified diff: a configured external diff
// program must not blind it.
func TestPolicyPairedIgnoresExternalDiff(t *testing.T) {
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": pairedPolicy,
		"web/app.js":         "console.log(1)\n",
		"sw.js":              "const CACHE_VERSION = 1\n",
	}, map[string]string{
		"web/app.js": "console.log(2)\n",
		"sw.js":      "const CACHE_VERSION = 2\n",
	})
	ext := filepath.Join(t.TempDir(), "ext-diff")
	if err := os.WriteFile(ext, []byte("#!/bin/sh\necho external formatter output\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "config", "diff.external", ext)
	if p := policyRuleOf(t, f.run(), "sw-bump"); !p.OK {
		t.Errorf("an external diff program hid the CACHE_VERSION bump: %+v", p)
	}
}

// A failed rule gates the verdicts that flag nothing, the early returns
// included: a change with no judgeable tests still fails its policy.
func TestPolicyFailGatesNonFlaggingVerdicts(t *testing.T) {
	// NO_PROD_CHANGE: a test-only change in a language with no adapter.
	f := newFixture(t, map[string]string{
		".oxred/policy.toml": "[[rules]]\nid = \"t\"\nkind = \"title\"\npattern = \"^feat\"\n",
		"Cargo.toml":         "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/foo.rs":         "pub fn abs(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/foo_tests.rs": "#[cfg(test)]\nmod tests {\n    #[test]\n    fn abs_positive() {\n        assert_eq!(2, 2);\n    }\n}\n",
	})
	r := runFixturePR(t, f, "chore: no marker")
	if r.Verdict != "POLICY_FAIL" || r.ExitCode != 22 {
		t.Errorf("NO_PROD_CHANGE run: verdict %s exit %d, want POLICY_FAIL 22", r.Verdict, r.ExitCode)
	}
	// UNSUPPORTED: the same change with a production file touched too.
	f2 := newFixture(t, map[string]string{
		".oxred/policy.toml": "[[rules]]\nid = \"t\"\nkind = \"title\"\npattern = \"^feat\"\n",
		"Cargo.toml":         "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/foo.rs":         "pub fn abs(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/foo.rs":       "pub fn abs(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
		"src/foo_tests.rs": "#[cfg(test)]\nmod tests {\n    #[test]\n    fn abs_positive() {\n        assert_eq!(2, 2);\n    }\n}\n",
	})
	r2 := runFixturePR(t, f2, "chore: no marker")
	if r2.Verdict != "POLICY_FAIL" || r2.ExitCode != 22 {
		t.Errorf("UNSUPPORTED run: verdict %s exit %d, want POLICY_FAIL 22", r2.Verdict, r2.ExitCode)
	}
	// A passing title leaves the verdict alone.
	if r3 := runFixturePR(t, f, "feat: marker"); r3.Verdict != "NO_PROD_CHANGE" {
		t.Errorf("passing policy changed the verdict to %s", r3.Verdict)
	}
}

// A policy file the base tree has is read or the run errors; only a path the
// base tree lacks means "no policy".
func TestPolicyConfigAtBase(t *testing.T) {
	f := newFixture(t, map[string]string{".oxred/policy.toml": pairedPolicy, "a.txt": "x\n"}, map[string]string{"a.txt": "y\n"})
	rn := func(repo, base string) *runner { return &runner{rc: &runCtx{repo: repo, base: base}} }
	if src, ok, err := rn(f.dir, f.base).policyConfigAtBase(context.Background()); err != nil || !ok || !strings.Contains(string(src), "sw-bump") {
		t.Errorf("config at base: ok=%v err=%v src=%q", ok, err, src)
	}
	none := newFixture(t, map[string]string{"a.txt": "x\n"}, map[string]string{"a.txt": "y\n"})
	if _, ok, err := rn(none.dir, none.base).policyConfigAtBase(context.Background()); err != nil || ok {
		t.Errorf("no config at base: ok=%v err=%v, want absent without an error", ok, err)
	}
	// an unreadable base commit is an error, not an absent policy
	if _, ok, err := rn(f.dir, strings.Repeat("0", 40)).policyConfigAtBase(context.Background()); err == nil || ok {
		t.Errorf("unreadable base: ok=%v err=%v, want an error", ok, err)
	}
}

// then_line's diff is read for the exact path: a bracketed route file must not
// pick up a sibling the pathspec would also match.
func TestDiffHunksPathIsLiteral(t *testing.T) {
	f := newFixture(t, map[string]string{
		"app/[id]/page.tsx": "a\n",
		"app/i/page.tsx":    "b\n",
	}, map[string]string{
		"app/[id]/page.tsx": "a2\n",
		"app/i/page.tsx":    "b2\n",
	})
	hs, err := diffHunks(context.Background(), f.dir, f.base, "HEAD", "app/[id]/page.tsx")
	if err != nil {
		t.Fatal(err)
	}
	var added []string
	for _, h := range hs {
		added = append(added, h.New...)
	}
	if len(added) != 1 || added[0] != "a2" {
		t.Errorf("added lines %v, want only [a2] from app/[id]/page.tsx", added)
	}
}

// The block is read as a node tree: a wide mapping and an alias bomb in a
// PR-controlled header cost no key comparison and no expansion.
func TestFrontMatterKeysIsBounded(t *testing.T) {
	var wide strings.Builder
	wide.WriteString("---\n")
	for i := 0; i < 50000; i++ {
		fmt.Fprintf(&wide, "k%d: v\n", i)
	}
	wide.WriteString("---\n")
	var bomb strings.Builder
	bomb.WriteString("---\na: &a [x, x, x, x, x, x, x, x, x]\n")
	for i, p := 'b', 'a'; i < 'b'+9; i, p = i+1, p+1 {
		fmt.Fprintf(&bomb, "%c: &%c [*%c, *%c, *%c, *%c, *%c, *%c, *%c, *%c, *%c]\n", i, i, p, p, p, p, p, p, p, p, p)
	}
	bomb.WriteString("---\n")
	start := time.Now()
	if k := frontMatterKeys([]byte(wide.String())); len(k) != 50000 {
		t.Errorf("wide mapping: %d keys, want 50000", len(k))
	}
	if k := frontMatterKeys([]byte(bomb.String())); !k["a"] || !k["j"] {
		t.Errorf("alias bomb: keys %v, want a..j", k)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("front matter parsing took %v", d)
	}
}

// --pr resolves the title from GitHub: an explicit --title beside it is a
// usage error, not an override.
func TestPolicyTitleWithPRIsUsageError(t *testing.T) {
	var out, errb bytes.Buffer
	if code := realMain([]string{"--pr", "1", "--title", "x", "--repo", t.TempDir()}, &out, &errb); code != exitCodes["USAGE"] || !strings.Contains(errb.String(), "--title") {
		t.Errorf("code %d stderr %q, want USAGE naming --title", code, errb.String())
	}
}

// The check is whether --title was given, not whether its value is empty:
// --pr N --title= is the same usage error as --pr N --title=foo. An empty
// --title on a --base/--head run stays "no title" and is not this error.
func TestPolicyEmptyTitleWithPRIsUsageError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantTitle bool
	}{
		// Mutation: replace the titleSet condition in runMain by the old
		// o.prTitle != "" and this case fails by assertion (the empty title
		// slips past the title check to the repo check's different message).
		{name: "equals_empty_value", args: []string{"--pr", "5", "--title=", "--repo", "someowner/some-repo"}, wantTitle: true},
		{name: "separate_empty_value", args: []string{"--pr", "5", "--title", "", "--repo", "someowner/some-repo"}, wantTitle: true},
		{name: "base_head_empty_title", args: []string{"--base", "A", "--head", "B", "--title=", "--repo", "someowner/some-repo"}, wantTitle: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := realMain(tc.args, &out, &errb)
			if tc.wantTitle {
				if code != exitCodes["USAGE"] || !strings.Contains(errb.String(), "--title is for --base/--head runs") {
					t.Errorf("code %d stderr %q, want USAGE naming --title", code, errb.String())
				}
				return
			}
			// Not a usage error for that reason: the run gets past the title
			// check and stops at the repo check with a different error.
			if code != exitCodes["USAGE"] {
				t.Errorf("code %d, want USAGE from the repo check: %s", code, errb.String())
			}
			if strings.Contains(errb.String(), "--title is for --base/--head runs") {
				t.Errorf("code %d stderr %q: an empty --title on a --base/--head run is not the --pr usage error", code, errb.String())
			}
			if !strings.Contains(errb.String(), "local git checkout path") {
				t.Errorf("code %d stderr %q: want the repo-check error, past the title check", code, errb.String())
			}
		})
	}
}
