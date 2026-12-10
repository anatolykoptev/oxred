// SPDX-License-Identifier: Apache-2.0

package main

// The policy stage: repo-declared paired-change rules in .oxred/policy.toml,
// checked mechanically before the LLM reviewers see the PR. The config is
// read from the base commit (never the head), so a PR cannot relax its own
// rules; no file at base means the stage is skipped and nothing in the report
// changes. A config that does not parse is a run error: a repo whose policy
// file is broken must not pass silently.
//
// A failed rule turns a RED run into POLICY_FAIL (exit 22). Every other
// verdict is already nonzero and flagging, so it is kept as it is and the
// failure is recorded as policy_ok: false plus the policy section; the
// history counts it in policy_failures for `oxred stats`.

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
)

// policyConfigPath is the policy file. Only its version at the base commit is
// ever read.
const policyConfigPath = ".oxred/policy.toml"

// globs is one rule's glob list: a bare string or an array of strings. The
// patterns are doublestar globs over repo-relative paths.
type globs []string

func (g *globs) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		if x == "" {
			return fmt.Errorf("a glob list entry is empty")
		}
		*g = append(*g, x)
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok || s == "" {
				return fmt.Errorf("glob list entry is not a non-empty string: %v", e)
			}
			*g = append(*g, s)
		}
	default:
		return fmt.Errorf("glob list is neither a string nor an array of strings: %T", v)
	}
	return nil
}

// policyRule is one [[rules]] entry. The compiled regexes are filled in by
// parsePolicyConfig, which also rejects an entry that cannot work.
type policyRule struct {
	ID          string   `toml:"id"`
	Kind        string   `toml:"kind"`
	When        globs    `toml:"when,omitempty"`
	Then        globs    `toml:"then,omitempty"`
	ThenLine    string   `toml:"then_line,omitempty"`
	Pattern     string   `toml:"pattern,omitempty"`
	FrontMatter []string `toml:"front_matter,omitempty"`
	Exempt      string   `toml:"exempt,omitempty"`

	thenLineRe, patternRe *regexp.Regexp
}

type policyConfig struct {
	Rules []policyRule `toml:"rules"`
}

// policyResult is one rule's outcome in the report's policy section.
type policyResult struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	OK         bool     `json:"ok"`
	Files      []string `json:"files,omitempty"`
	Message    string   `json:"message,omitempty"`
	ExemptHint string   `json:"exempt_hint,omitempty"`
}

// parsePolicyConfig parses and validates the config: every id present and
// unique, a known kind with its required fields, and every glob and regex
// compiled up front, so a broken rule is a config error and never a surprise
// mid-check.
func parsePolicyConfig(src []byte) (*policyConfig, error) {
	var cfg policyConfig
	if err := toml.Unmarshal(src, &cfg); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range cfg.Rules {
		r := &cfg.Rules[i]
		where := fmt.Sprintf("rule %d", i+1)
		if r.ID != "" {
			where = fmt.Sprintf("rule %q", r.ID)
		}
		switch {
		case r.ID == "":
			return nil, fmt.Errorf("%s: id is required", where)
		case seen[r.ID]:
			return nil, fmt.Errorf("%s: duplicate id", where)
		}
		seen[r.ID] = true
		switch r.Kind {
		case "paired":
			if len(r.Then) == 0 {
				return nil, fmt.Errorf("%s: a paired rule needs then", where)
			}
		case "title":
			if r.Pattern == "" {
				return nil, fmt.Errorf("%s: a title rule needs pattern", where)
			}
		case "new_file":
			if len(r.Then) == 0 && len(r.FrontMatter) == 0 {
				return nil, fmt.Errorf("%s: a new_file rule needs then or front_matter", where)
			}
		case "mode":
		default:
			return nil, fmt.Errorf("%s: unknown kind %q (paired, title, new_file, mode)", where, r.Kind)
		}
		for name, list := range map[string]globs{"when": r.When, "then": r.Then} {
			for _, pat := range list {
				if !doublestar.ValidatePattern(pat) {
					return nil, fmt.Errorf("%s: %s glob %q is not a valid doublestar pattern", where, name, pat)
				}
			}
		}
		if r.ThenLine != "" {
			re, err := regexp.Compile(r.ThenLine)
			if err != nil {
				return nil, fmt.Errorf("%s: then_line %q: %w", where, r.ThenLine, err)
			}
			r.thenLineRe = re
		}
		if r.Kind == "title" && r.Pattern != "" {
			re, err := regexp.Compile(r.Pattern)
			if err != nil {
				return nil, fmt.Errorf("%s: pattern %q: %w", where, r.Pattern, err)
			}
			r.patternRe = re
		}
	}
	return &cfg, nil
}

// policyStage loads .oxred/policy.toml at the base commit and checks the
// change against it. It needs no tree (only git show/diff against the
// caller's repo), so it runs before the clone. No file at base, or a file
// with no rules: the stage is skipped and the report carries no policy
// fields.
func (r *runner) policyStage(ctx context.Context) error {
	src, ok := r.rc.bl.get(ctx, r.rc.base, policyConfigPath)
	if !ok {
		return nil
	}
	cfg, err := parsePolicyConfig(src)
	if err != nil {
		return fmt.Errorf("%s at the base commit: %w", policyConfigPath, err)
	}
	if len(cfg.Rules) == 0 {
		return nil // an empty ruleset behaves like no file
	}
	res, err := r.checkPolicy(ctx, cfg)
	if err != nil {
		return err
	}
	okAll := true
	for _, p := range res {
		if !p.OK {
			okAll = false
		}
	}
	r.rep.Policy, r.rep.PolicyOK = res, &okAll
	return nil
}

// checkPolicy evaluates every rule in config order. An exempt marker present
// in the PR title skips its rule before anything else looks at it.
func (r *runner) checkPolicy(ctx context.Context, cfg *policyConfig) ([]policyResult, error) {
	paths := make([]string, 0, len(r.changes))
	for _, c := range r.changes {
		paths = append(paths, c.Path)
	}
	var out []policyResult
	for i := range cfg.Rules {
		rule := &cfg.Rules[i]
		res := policyResult{ID: rule.ID, Kind: rule.Kind, ExemptHint: rule.Exempt}
		if rule.Exempt != "" && r.rc.opt.prTitle != "" && strings.Contains(r.rc.opt.prTitle, rule.Exempt) {
			res.OK = true
			res.Message = fmt.Sprintf("exempted by %q in the PR title", rule.Exempt)
			out = append(out, res)
			continue
		}
		var err error
		switch rule.Kind {
		case "paired":
			res.OK, res.Files, res.Message, err = r.checkPaired(ctx, rule, paths)
		case "title":
			res.OK, res.Files, res.Message = r.checkTitle(rule, paths)
		case "new_file":
			res.OK, res.Files, res.Message, err = r.checkNewFile(ctx, rule, paths)
		case "mode":
			res.OK, res.Files, res.Message, err = r.checkMode(ctx, rule)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

// checkPaired: some changed path matches when ⇒ some changed path matches
// then; with then_line, that path's diff must also add a line matching the
// regex (e.g. a cache version bump).
func (r *runner) checkPaired(ctx context.Context, rule *policyRule, paths []string) (bool, []string, string, error) {
	trig := matchGlobs(rule.When, paths)
	if len(trig) == 0 {
		return true, nil, "no changed file matches the trigger globs", nil
	}
	then := matchGlobs(rule.Then, paths)
	if len(then) == 0 {
		return false, trig, fmt.Sprintf("%d changed file(s) match %s, but no changed file matches %s",
			len(trig), globList(rule.When), globList(rule.Then)), nil
	}
	if rule.thenLineRe != nil {
		hit := ""
		for _, p := range then {
			hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, p)
			if err != nil {
				return false, nil, "", err
			}
			for _, h := range hs {
				for _, ln := range h.New {
					if rule.thenLineRe.MatchString(ln) {
						hit = p
						break
					}
				}
				if hit != "" {
					break
				}
			}
			if hit != "" {
				break
			}
		}
		if hit == "" {
			return false, then, fmt.Sprintf("the changed file(s) matching %s add no line matching %q",
				globList(rule.Then), rule.ThenLine), nil
		}
	}
	return true, trig, "", nil
}

// checkTitle: the PR title must match pattern, optionally only when the when
// globs changed. oxred knows the title only in --pr mode; without one the
// rule is skipped, not failed.
func (r *runner) checkTitle(rule *policyRule, paths []string) (bool, []string, string) {
	if len(rule.When) > 0 && len(matchGlobs(rule.When, paths)) == 0 {
		return true, nil, "no changed file matches the trigger globs; the title rule does not apply"
	}
	if r.rc.opt.prTitle == "" {
		return true, nil, "skipped: oxred knows the PR title only in --pr mode"
	}
	if !rule.patternRe.MatchString(r.rc.opt.prTitle) {
		return false, nil, fmt.Sprintf("PR title %q does not match %q", r.rc.opt.prTitle, rule.Pattern)
	}
	return true, nil, ""
}

// checkNewFile: an added file matching when ⇒ the then file(s) must also
// change, and the added file must carry the front_matter keys in its leading
// YAML front-matter block.
func (r *runner) checkNewFile(ctx context.Context, rule *policyRule, paths []string) (bool, []string, string, error) {
	var added []string
	for _, c := range r.changes {
		if c.Status == 'A' && globMatchesAny(rule.When, c.Path) {
			added = append(added, c.Path)
		}
	}
	if len(added) == 0 {
		return true, nil, "no added file matches the trigger globs", nil
	}
	var bad []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			bad = append(bad, p)
		}
	}
	var descs []string
	if len(rule.Then) > 0 && len(matchGlobs(rule.Then, paths)) == 0 {
		for _, p := range added {
			add(p)
		}
		descs = append(descs, fmt.Sprintf("added file(s) matching %s require a change to %s, but no changed file matches it",
			globList(rule.When), globList(rule.Then)))
	}
	for _, p := range added {
		if len(rule.FrontMatter) == 0 {
			continue
		}
		content, _ := r.rc.bl.get(ctx, r.rc.head, p)
		keys := frontMatterKeys(content)
		var miss []string
		for _, k := range rule.FrontMatter {
			if !keys[k] {
				miss = append(miss, k)
			}
		}
		if len(miss) > 0 {
			add(p)
			descs = append(descs, fmt.Sprintf("%s has no front-matter key(s): %s", p, strings.Join(miss, ", ")))
		}
	}
	if len(bad) > 0 {
		return false, bad, strings.Join(descs, "; "), nil
	}
	return true, nil, "", nil
}

// checkMode: a changed file matching when (default: every changed file) must
// not lose its executable bit (100755→100644 in git diff --summary).
func (r *runner) checkMode(ctx context.Context, rule *policyRule) (bool, []string, string, error) {
	out, err := gitCmd(ctx, r.rc.repo, "-c", "core.quotePath=false", "diff", "--summary", "--no-renames", r.rc.mb, r.rc.head)
	if err != nil {
		return false, nil, "", err
	}
	var lost []string
	for _, ln := range strings.Split(string(out), "\n") {
		old, newMode, p, ok := parseModeChange(ln)
		if !ok || old != "100755" || newMode != "100644" {
			continue
		}
		if globMatchesAny(rule.When, p) {
			lost = append(lost, p)
		}
	}
	if len(lost) > 0 {
		return false, lost, fmt.Sprintf("file(s) lost the executable bit: %s", strings.Join(lost, ", ")), nil
	}
	return true, nil, "", nil
}

// parseModeChange parses one `git diff --summary` line of the shape
// " mode change 100755 => 100644 path".
func parseModeChange(ln string) (oldMode, newMode, path string, ok bool) {
	ln = strings.TrimLeft(ln, " ")
	const prefix = "mode change "
	if !strings.HasPrefix(ln, prefix) {
		return "", "", "", false
	}
	rest := ln[len(prefix):]
	i := strings.Index(rest, " => ")
	if i < 0 {
		return "", "", "", false
	}
	oldMode, rest = rest[:i], rest[i+len(" => "):]
	j := strings.Index(rest, " ")
	if j < 0 {
		return "", "", "", false
	}
	return oldMode, rest[:j], rest[j+1:], true
}

// frontMatterKeys returns the keys of a file's leading YAML front-matter
// block (a "---" line, then "key: value" lines, then a closing "---"). No
// block gives no keys.
func frontMatterKeys(content []byte) map[string]bool {
	lines := strings.Split(string(content), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return nil
	}
	keys := map[string]bool{}
	for _, ln := range lines[1:] {
		ln = strings.TrimRight(ln, "\r")
		if ln == "---" {
			break
		}
		if i := strings.Index(ln, ":"); i > 0 {
			keys[strings.TrimSpace(ln[:i])] = true
		}
	}
	return keys
}

// matchGlobs returns the paths matching any of the globs; no globs matches
// every path (the mode rule's documented default, and the reading of a
// paired or new_file rule that declares no when).
func matchGlobs(g globs, paths []string) []string {
	var out []string
	for _, p := range paths {
		if globMatchesAny(g, p) {
			out = append(out, p)
		}
	}
	return out
}

func globMatchesAny(g globs, path string) bool {
	if len(g) == 0 {
		return true
	}
	for _, pat := range g {
		if m, err := doublestar.Match(pat, path); err == nil && m {
			return true
		}
	}
	return false
}

func globList(g globs) string { return `"` + strings.Join(g, `" or "`) + `"` }

// policyFailures counts the failed rules of the report.
func (r *runner) policyFailures() int {
	n := 0
	for _, p := range r.rep.Policy {
		if !p.OK {
			n++
		}
	}
	return n
}
