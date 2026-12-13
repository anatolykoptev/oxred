// SPDX-License-Identifier: Apache-2.0

package main

// Policy stage tests: every rule kind against throwaway fixture repos (each
// check goes RED when its logic is reverted), plus the wiring: the config is
// read from the base commit (a head-only config is ignored, a head edit of the
// base config cannot relax it), exempt markers skip rules, no config leaves
// the output unchanged, and the verdict, exit code and history carry the
// failure.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fxFile is one fixture file with its mode: exec sets the executable bit.
type fxFile struct {
	content string
	exec    bool
}

// newModeFixture commits base, then head, in a throwaway repo; every file of
// both commits carries the mode it declares (newFixture always writes 0644 and
// cannot exercise the mode rule).
func newModeFixture(t *testing.T, base, head map[string]fxFile) *fixture {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	write := func(files map[string]fxFile) {
		for p, f := range files {
			full := filepath.Join(dir, p)
			os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(f.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if f.exec {
				if err := os.Chmod(full, 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chmod(full, 0o644); err != nil {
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

// policyRun runs the policy stage over a fixture's base..HEAD change set.
func policyRun(t *testing.T, f *fixture, title string, titleKnown bool, cfg *policyConfig) []policyRuleResult {
	t.Helper()
	ctx := context.Background()
	changes, err := changedFiles(ctx, f.dir, f.base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	bl := &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}}
	out, err := policyStage(ctx, f.dir, f.base, "HEAD", changes, title, titleKnown, bl, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func oneResult(t *testing.T, out []policyRuleResult) policyRuleResult {
	t.Helper()
	if len(out) != 1 {
		t.Fatalf("got %d rule results, want 1: %+v", len(out), out)
	}
	return out[0]
}

// ---- paired ------------------------------------------------------------------

// A web change without the sw.js change fails the paired rule; the sw.js
// change satisfies it; then_line demands an added line the regex matches.
func TestPolicyPaired(t *testing.T) {
	webBase := map[string]fxFile{
		"web/app.js":   {content: "a\n"},
		"public/sw.js": {content: "CACHE_VERSION = \"v1\"\n"},
	}
	paired := &policyConfig{Rules: []policyRule{{
		ID: "sw-bump", Kind: kindPaired,
		When: globList{"web/**"}, Then: globList{"public/sw.js"},
	}}}
	withLine := &policyConfig{Rules: []policyRule{{
		ID: "sw-bump", Kind: kindPaired,
		When:     globList{"web/**"},
		Then:     globList{"public/sw.js"},
		ThenLine: "CACHE_VERSION", thenLine: regexp.MustCompile("CACHE_VERSION"),
	}}}

	t.Run("missing_then_fails", func(t *testing.T) {
		f := newModeFixture(t, webBase, map[string]fxFile{"web/app.js": {content: "b\n"}})
		res := oneResult(t, policyRun(t, f, "", false, paired))
		if res.Ok {
			t.Errorf("web change without a public/sw.js change passed: %+v", res)
		}
		if strings.Join(res.Files, ",") != "web/app.js" {
			t.Errorf("files %v, want the when-matched web/app.js", res.Files)
		}
	})

	t.Run("then_change_passes", func(t *testing.T) {
		f := newModeFixture(t, webBase, map[string]fxFile{
			"web/app.js":   {content: "b\n"},
			"public/sw.js": {content: "CACHE_VERSION = \"v2\"\n"},
		})
		if res := oneResult(t, policyRun(t, f, "", false, paired)); !res.Ok {
			t.Errorf("web change with the sw.js change failed: %+v", res)
		}
	})

	t.Run("not_triggered", func(t *testing.T) {
		f := newModeFixture(t, webBase, map[string]fxFile{"README.md": {content: "x\n"}})
		if res := oneResult(t, policyRun(t, f, "", false, paired)); !res.Ok {
			t.Errorf("untriggered rule failed: %+v", res)
		}
	})

	t.Run("then_line_must_be_added", func(t *testing.T) {
		// The sw.js change touches a line that does not bump the cache version.
		f := newModeFixture(t, webBase, map[string]fxFile{
			"web/app.js":   {content: "b\n"},
			"public/sw.js": {content: "CACHE_VERSION = \"v1\"\n// touched\n"},
		})
		if res := oneResult(t, policyRun(t, f, "", false, withLine)); res.Ok {
			t.Errorf("then_line passed without an added matching line: %+v", res)
		}
		f2 := newModeFixture(t, webBase, map[string]fxFile{
			"web/app.js":   {content: "b\n"},
			"public/sw.js": {content: "CACHE_VERSION = \"v2\"\n"},
		})
		if res := oneResult(t, policyRun(t, f2, "", false, withLine)); !res.Ok {
			t.Errorf("then_line failed with an added matching line: %+v", res)
		}
	})
}

// ---- title -------------------------------------------------------------------

// The PR title must match the pattern; the rule only applies when a `when`
// glob changed; without a title source it reports as skipped.
func TestPolicyTitle(t *testing.T) {
	base := map[string]fxFile{"src/a.go": {content: "package a\n"}}
	head := map[string]fxFile{
		"src/a.go":     {content: "package a\n"},
		"web/b.js":     {content: "b\n"},
		"README.md":    {content: "x\n"},
		"go.mod":       {content: "module m\n"},
		"m_test.go":    {content: "package main\n"},
		"CHANGELOG.md": {content: "c\n"},
	}
	titleRule := &policyConfig{Rules: []policyRule{{
		ID: "conv", Kind: kindTitle,
		Pattern: "^feat(\\(|: )", pattern: regexp.MustCompile("^feat(\\(|: )"),
	}}}
	gated := &policyConfig{Rules: []policyRule{{
		ID: "conv", Kind: kindTitle, When: globList{"web/**"},
		Pattern: "^feat(\\(|: )", pattern: regexp.MustCompile("^feat(\\(|: )"),
	}}}

	t.Run("matching_title_passes", func(t *testing.T) {
		f := newModeFixture(t, base, head)
		if res := oneResult(t, policyRun(t, f, "feat(ui): x", true, titleRule)); !res.Ok {
			t.Errorf("matching title failed: %+v", res)
		}
	})

	t.Run("other_title_fails", func(t *testing.T) {
		f := newModeFixture(t, base, head)
		res := oneResult(t, policyRun(t, f, "chore: x", true, titleRule))
		if res.Ok {
			t.Errorf("non-matching title passed: %+v", res)
		}
		if !strings.Contains(res.Message, "chore: x") {
			t.Errorf("message does not name the title: %s", res.Message)
		}
	})

	t.Run("when_gates", func(t *testing.T) {
		// No web/** path changed: the title is not judged.
		f := newModeFixture(t, base, map[string]fxFile{"src/a.go": {content: "package a\n// x\n"}})
		if res := oneResult(t, policyRun(t, f, "chore: x", true, gated)); !res.Ok {
			t.Errorf("rule fired without a when match: %+v", res)
		}
		f2 := newModeFixture(t, base, head)
		if res := oneResult(t, policyRun(t, f2, "chore: x", true, gated)); res.Ok {
			t.Errorf("gated rule passed with a when match and a bad title: %+v", res)
		}
	})

	t.Run("no_title_skips", func(t *testing.T) {
		f := newModeFixture(t, base, head)
		res := oneResult(t, policyRun(t, f, "", false, titleRule))
		if !res.Ok || !strings.Contains(res.Message, "skipped") {
			t.Errorf("title rule without a title source: %+v", res)
		}
	})
}

// ---- new_file ----------------------------------------------------------------

// An added file matching `when` requires the `then` paths to change and must
// carry the `front_matter` keys in its leading YAML block.
func TestPolicyNewFile(t *testing.T) {
	base := map[string]fxFile{"docs/INDEX.md": {content: "# index\n"}}
	paired := &policyConfig{Rules: []policyRule{{
		ID: "plan-doc", Kind: kindNewFile,
		When: globList{"docs/plans/**"}, Then: globList{"docs/INDEX.md"},
	}}}
	fm := &policyConfig{Rules: []policyRule{{
		ID: "plan-doc", Kind: kindNewFile,
		When: globList{"docs/plans/**"}, Then: globList{"docs/INDEX.md"},
		FrontMatter: []string{"title", "status"},
	}}}

	t.Run("missing_then_fails", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{"docs/plans/2026-x.md": {content: "# plan\n"}})
		res := oneResult(t, policyRun(t, f, "", false, paired))
		if res.Ok {
			t.Errorf("plan doc without the INDEX change passed: %+v", res)
		}
		if strings.Join(res.Files, ",") != "docs/plans/2026-x.md" {
			t.Errorf("files %v, want the added plan doc", res.Files)
		}
	})

	t.Run("then_change_passes", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{
			"docs/plans/2026-x.md": {content: "# plan\n"},
			"docs/INDEX.md":        {content: "# index\n- plan\n"},
		})
		if res := oneResult(t, policyRun(t, f, "", false, paired)); !res.Ok {
			t.Errorf("plan doc with the INDEX change failed: %+v", res)
		}
	})

	t.Run("front_matter_keys", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{
			"docs/plans/2026-x.md": {content: "# plan\nno front matter\n"},
			"docs/INDEX.md":        {content: "# index\n- plan\n"},
		})
		res := oneResult(t, policyRun(t, f, "", false, fm))
		if res.Ok {
			t.Errorf("added file without front matter passed: %+v", res)
		}
		if !strings.Contains(res.Message, "title") || !strings.Contains(res.Message, "status") {
			t.Errorf("message does not name the missing keys: %s", res.Message)
		}
		f2 := newModeFixture(t, base, map[string]fxFile{
			"docs/plans/2026-x.md": {content: "---\ntitle: T\nstatus: open\n---\n\n# plan\n"},
			"docs/INDEX.md":        {content: "# index\n- plan\n"},
		})
		if res := oneResult(t, policyRun(t, f2, "", false, fm)); !res.Ok {
			t.Errorf("added file with the front-matter keys failed: %+v", res)
		}
	})

	t.Run("not_triggered", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{"docs/other.md": {content: "x\n"}})
		if res := oneResult(t, policyRun(t, f, "", false, fm)); !res.Ok {
			t.Errorf("untriggered rule failed: %+v", res)
		}
	})
}

// ---- mode --------------------------------------------------------------------

// A changed file must not lose its executable bit; `when` narrows which files
// the rule covers, without it every changed file counts.
func TestPolicyMode(t *testing.T) {
	base := map[string]fxFile{
		"scripts/run.sh": {content: "#!/bin/sh\ntrue\n", exec: true},
		"tools/lint.sh":  {content: "#!/bin/sh\ntrue\n", exec: true},
	}
	gated := &policyConfig{Rules: []policyRule{{
		ID: "keep-exec", Kind: kindMode, When: globList{"scripts/**"},
	}}}
	all := &policyConfig{Rules: []policyRule{{ID: "keep-exec", Kind: kindMode}}}

	t.Run("lost_bit_fails", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{
			"scripts/run.sh": {content: "#!/bin/sh\nfalse\n"},
		})
		res := oneResult(t, policyRun(t, f, "", false, gated))
		if res.Ok {
			t.Errorf("100755 => 100644 passed: %+v", res)
		}
		if strings.Join(res.Files, ",") != "scripts/run.sh" {
			t.Errorf("files %v, want scripts/run.sh", res.Files)
		}
	})

	t.Run("kept_bit_passes", func(t *testing.T) {
		f := newModeFixture(t, base, map[string]fxFile{
			"scripts/run.sh": {content: "#!/bin/sh\nfalse\n", exec: true},
		})
		if res := oneResult(t, policyRun(t, f, "", false, gated)); !res.Ok {
			t.Errorf("kept exec bit failed: %+v", res)
		}
	})

	t.Run("when_narrows", func(t *testing.T) {
		// tools/lint.sh loses its bit: outside `scripts/**`, the gated rule
		// passes; the ungated rule fails on it.
		f := newModeFixture(t, base, map[string]fxFile{
			"scripts/run.sh": {content: "#!/bin/sh\ntrue\n", exec: true},
			"tools/lint.sh":  {content: "#!/bin/sh\ntrue\n"},
		})
		if res := oneResult(t, policyRun(t, f, "", false, gated)); !res.Ok {
			t.Errorf("gated rule fired outside its globs: %+v", res)
		}
		res := oneResult(t, policyRun(t, f, "", false, all))
		if res.Ok || strings.Join(res.Files, ",") != "tools/lint.sh" {
			t.Errorf("ungated rule missed the lost bit: %+v", res)
		}
	})
}

// ---- exempt markers ----------------------------------------------------------

// The exempt marker present in the PR title skips the rule; absent, the rule
// still applies.
func TestPolicyExemptMarker(t *testing.T) {
	f := newModeFixture(t,
		map[string]fxFile{"web/app.js": {content: "a\n"}},
		map[string]fxFile{"web/app.js": {content: "b\n"}})
	cfg := &policyConfig{Rules: []policyRule{{
		ID: "sw-bump", Kind: kindPaired,
		When: globList{"web/**"}, Then: globList{"public/sw.js"},
		Exempt: "[no-sw-bump]",
	}}}
	t.Run("marker_skips", func(t *testing.T) {
		res := oneResult(t, policyRun(t, f, "feat: x [no-sw-bump]", true, cfg))
		if !res.Ok {
			t.Errorf("exempt marker did not skip the rule: %+v", res)
		}
		if res.ExemptHint != "[no-sw-bump]" {
			t.Errorf("exempt_hint %q, want the marker", res.ExemptHint)
		}
	})
	t.Run("no_marker_fails", func(t *testing.T) {
		if res := oneResult(t, policyRun(t, f, "feat: x", true, cfg)); res.Ok {
			t.Errorf("rule passed without the marker: %+v", res)
		}
	})
}

// ---- config parsing ----------------------------------------------------------

func TestPolicyParseConfig(t *testing.T) {
	t.Run("all_kinds", func(t *testing.T) {
		cfg, err := parsePolicyConfig([]byte(`
[[rule]]
id = "sw-bump"
kind = "paired"
when = ["web/**", "src/app/**"]
then = "public/sw.js"
then_line = 'CACHE_VERSION'
exempt = "[no-sw-bump]"

[[rule]]
id = "conv"
kind = "title"
pattern = "^feat(\\(|: )"

[[rule]]
id = "plan-doc"
kind = "new_file"
when = ["docs/plans/**"]
then = ["docs/INDEX.md"]
front_matter = ["title", "status"]

[[rule]]
id = "keep-exec"
kind = "mode"
`))
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Rules) != 4 {
			t.Fatalf("got %d rules, want 4", len(cfg.Rules))
		}
		if len(cfg.Rules[0].When) != 2 || len(cfg.Rules[0].Then) != 1 {
			t.Errorf("string/array globs not parsed: %+v", cfg.Rules[0])
		}
		if cfg.Rules[0].thenLine == nil || cfg.Rules[1].pattern == nil {
			t.Errorf("regexes not compiled")
		}
	})
	for name, doc := range map[string]string{
		"unknown_kind":     "[[rule]]\nid = \"x\"\nkind = \"lint\"\n",
		"paired_no_then":   "[[rule]]\nid = \"x\"\nkind = \"paired\"\nwhen = [\"a/**\"]\n",
		"new_file_neither": "[[rule]]\nid = \"x\"\nkind = \"new_file\"\nwhen = [\"a/**\"]\n",
		"title_no_pattern": "[[rule]]\nid = \"x\"\nkind = \"title\"\n",
		"duplicate_id":     "[[rule]]\nid = \"x\"\nkind = \"mode\"\n[[rule]]\nid = \"x\"\nkind = \"mode\"\n",
		"empty_id":         "[[rule]]\nkind = \"mode\"\n",
		"bad_regex":        "[[rule]]\nid = \"x\"\nkind = \"title\"\npattern = \"(\"\n",
		"bad_glob":         "[[rule]]\nid = \"x\"\nkind = \"mode\"\nwhen = [\"a/[\"\n",
		"unknown_key":      "[[rule]]\nid = \"x\"\nkind = \"mode\"\nwen = [\"a/**\"]\n",
		"top_key":          "[[policy]]\n[[rule]]\nid = \"x\"\nkind = \"mode\"\n",
		"bad_toml":         "this is not toml [[[",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parsePolicyConfig([]byte(doc)); err == nil {
				t.Errorf("invalid config parsed: %s", doc)
			}
		})
	}
}

// ---- the stage in a run: verdict, exit code, history -------------------------

// policyGoBase is the RED fixture's base with a policy config whose rule the
// fixture's head breaks: the change touches m.go but never CHANGELOG.md.
const policyFailToml = "[[rule]]\nid = \"changelog\"\nkind = \"paired\"\nwhen = [\"m.go\"]\nthen = [\"CHANGELOG.md\"]\nexempt = \"[no-changelog]\"\n"

func goFixtureHead(order bool) map[string]string {
	head := map[string]string{
		"m.go":      "package fx\n\nfunc Order(xs []int) []int { return xs }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestCandidatesOrder(t *testing.T) {\n\tgot := Order([]int{2, 1})\n\tif len(got) != 2 || got[0] != 1 {\n\t\tt.Fatalf(\"order %v\", got)\n\t}\n}\n",
	}
	if order {
		head["m.go"] = "package fx\n\nimport \"sort\"\n\nfunc Order(xs []int) []int {\n\tsort.Ints(xs)\n\treturn xs\n}\n"
	}
	return head
}

// A policy failure on a clean test verdict: POLICY_FAIL, exit 22, the policy
// section, and the history record counting the failure.
func TestPolicyVerdictFail(t *testing.T) {
	base := map[string]string{"go.mod": goMod, "m.go": "package fx\n\nfunc Order(xs []int) []int { return xs }\n", ".oxred/policy.toml": policyFailToml}
	f := newFixture(t, base, goFixtureHead(true))
	hist := filepath.Join(t.TempDir(), "h.jsonl")
	r := f.run("--history", hist)
	if r.Verdict != "POLICY_FAIL" {
		t.Errorf("verdict %s, want POLICY_FAIL (%s)", r.Verdict, r.Reason)
	}
	if r.ExitCode != 22 {
		t.Errorf("exit %d, want 22", r.ExitCode)
	}
	if r.PolicyOK == nil || *r.PolicyOK {
		t.Errorf("policy_ok %v, want false", r.PolicyOK)
	}
	res := oneResult(t, r.Policy)
	if res.ID != "changelog" || res.Ok || res.ExemptHint != "[no-changelog]" {
		t.Errorf("policy section: %+v", res)
	}
	recs, bad, err := readHistory(hist)
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("records=%d bad=%d err=%v", len(recs), bad, err)
	}
	if recs[0].Verdict != "POLICY_FAIL" || recs[0].ExitCode != 22 || recs[0].PolicyFailures != 1 {
		t.Errorf("history record: %+v", recs[0])
	}
}

// A policy failure must not hide a worse test verdict: NOT_RED is kept, and
// the failure is additive (policy_ok false, the policy section, the history
// count) with the test verdict's exit code.
func TestPolicyVerdictKept(t *testing.T) {
	base := map[string]string{"go.mod": goMod, "m.go": "package fx\n\nfunc F() int { return 1 }\n", ".oxred/policy.toml": policyFailToml}
	head := map[string]string{
		"m.go":      "package fx\n\nfunc F() int { return 2 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif 1 != 1 {\n\t\tt.Fatal(\"x\")\n\t}\n}\n",
	}
	f := newFixture(t, base, head)
	hist := filepath.Join(t.TempDir(), "h.jsonl")
	r := f.run("--history", hist)
	if r.Verdict != "NOT_RED" {
		t.Errorf("verdict %s, want NOT_RED kept (%s)", r.Verdict, r.Reason)
	}
	if r.ExitCode != 10 {
		t.Errorf("exit %d, want 10", r.ExitCode)
	}
	if r.PolicyOK == nil || *r.PolicyOK {
		t.Errorf("policy_ok %v, want false", r.PolicyOK)
	}
	if len(r.Policy) != 1 || r.Policy[0].Ok {
		t.Errorf("policy section: %+v", r.Policy)
	}
	recs, _, err := readHistory(hist)
	if err != nil || len(recs) != 1 {
		t.Fatalf("records err=%v", err)
	}
	if recs[0].PolicyFailures != 1 {
		t.Errorf("history record: %+v", recs[0])
	}
}

// The config is read from the base commit: a head-only config is ignored (the
// output is unchanged, as without any config), and a head edit of the base
// config cannot relax the rules the base declared.
func TestPolicyReadsBaseNotHead(t *testing.T) {
	plainBase := map[string]string{"go.mod": goMod, "m.go": "package fx\n\nfunc Order(xs []int) []int { return xs }\n"}
	t.Run("head_only_config_ignored", func(t *testing.T) {
		head := goFixtureHead(true)
		head[".oxred/policy.toml"] = policyFailToml
		f := newFixture(t, plainBase, head)
		r := f.run()
		if r.Verdict != "RED" {
			t.Errorf("verdict %s, want RED (head-only config ignored): %s", r.Verdict, r.Reason)
		}
		if r.PolicyOK != nil || r.Policy != nil {
			t.Errorf("stage ran on a head-only config: policy_ok=%v policy=%+v", r.PolicyOK, r.Policy)
		}
	})
	t.Run("head_cannot_relax_base_config", func(t *testing.T) {
		base := map[string]string{"go.mod": goMod, "m.go": "package fx\n\nfunc Order(xs []int) []int { return xs }\n", ".oxred/policy.toml": policyFailToml}
		head := goFixtureHead(true)
		// The head rewrites the policy away: the base's rule still applies.
		head[".oxred/policy.toml"] = "[[rule]]\nid = \"changelog\"\nkind = \"paired\"\nwhen = [\"never/**\"]\nthen = [\"never/**\"]\n"
		f := newFixture(t, base, head)
		r := f.run()
		if r.Verdict != "POLICY_FAIL" {
			t.Errorf("verdict %s, want POLICY_FAIL (base config wins): %s", r.Verdict, r.Reason)
		}
	})
	t.Run("no_config_unchanged", func(t *testing.T) {
		f := newFixture(t, plainBase, goFixtureHead(true))
		r := f.run()
		if r.Verdict != "RED" || r.PolicyOK != nil || r.Policy != nil {
			t.Errorf("no-config run changed: verdict %s policy_ok=%v policy=%+v", r.Verdict, r.PolicyOK, r.Policy)
		}
	})
}

// A config that does not parse is an ERROR, like any other tool failure.
func TestPolicyBadConfigIsError(t *testing.T) {
	base := map[string]string{"go.mod": goMod, "m.go": "package fx\n\nfunc F() int { return 1 }\n", ".oxred/policy.toml": "not toml [ [["}
	head := map[string]string{
		"m.go":      "package fx\n\nfunc F() int { return 2 }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif 1 != 1 {\n\t\tt.Fatal(\"x\")\n\t}\n}\n",
	}
	f := newFixture(t, base, head)
	r := f.run()
	if r.Verdict != "ERROR" || r.ExitCode != 3 {
		t.Errorf("verdict %s exit %d, want ERROR 3", r.Verdict, r.ExitCode)
	}
	if !strings.Contains(r.Error, policyConfigPath) {
		t.Errorf("error does not name the config: %s", r.Error)
	}
}

// ---- history and stats --------------------------------------------------------

// The record counts the failed rules and stats counts the runs.
func TestPolicyRecordAndStats(t *testing.T) {
	rep := &report{Policy: []policyRuleResult{{ID: "a", Ok: false}, {ID: "b", Ok: true}}}
	h := recordOf(rep)
	if h.PolicyFailures != 1 {
		t.Errorf("policy_failures %d, want 1", h.PolicyFailures)
	}
	// The record's JSON carries the count, and a clean run omits it.
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"policy_failures":1`) {
		t.Errorf("record JSON lacks policy_failures: %s", b)
	}
	var back histRecord
	if err := json.Unmarshal(b, &back); err != nil || back.PolicyFailures != 1 {
		t.Errorf("record round-trip: %+v err=%v", back, err)
	}
	if b2, _ := json.Marshal(recordOf(&report{})); strings.Contains(string(b2), "policy_failures") {
		t.Errorf("clean record carries policy_failures: %s", b2)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	recs := []histRecord{
		{V: historyVersion, TS: now, Repo: "o/n", Verdict: "POLICY_FAIL", ExitCode: 22, PolicyFailures: 1},
		{V: historyVersion, TS: now, Repo: "o/n", Verdict: "NOT_RED", ExitCode: 10, PolicyFailures: 2},
		{V: historyVersion, TS: now, Repo: "o/n", Verdict: "RED", ExitCode: 0},
	}
	s := computeStats(recs, time.Time{}, "", "")
	if s.PolicyFailedRuns != 2 {
		t.Errorf("policy_failed_runs %d, want 2", s.PolicyFailedRuns)
	}
	if !flagsProblem("POLICY_FAIL") {
		t.Errorf("POLICY_FAIL does not flag a problem")
	}
	if !conclusive("POLICY_FAIL") {
		t.Errorf("POLICY_FAIL is not conclusive (recheck would not follow it)")
	}
}

// The human report names each failed rule, its files and the exempt marker.
func TestPolicyHumanLine(t *testing.T) {
	ok := true
	rep := &report{Verdict: "POLICY_FAIL", ExitCode: 22, PolicyOK: &ok, Policy: []policyRuleResult{{
		ID: "changelog", Kind: kindPaired, Files: []string{"m.go"},
		Message:    "1 changed path(s) match the when globs but no changed path matches the then globs [CHANGELOG.md]",
		ExemptHint: "[no-changelog]",
	}}}
	var b strings.Builder
	writeHuman(&b, rep)
	out := b.String()
	if !strings.Contains(out, "policy changelog failed (paired)") || !strings.Contains(out, "m.go") || !strings.Contains(out, "[no-changelog]") {
		t.Errorf("human report lacks the failed-rule line:\n%s", out)
	}
}
