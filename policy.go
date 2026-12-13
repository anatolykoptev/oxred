// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
)

// The policy stage: mechanical paired-change rules a repository declares in
// .oxred/policy.toml, checked after the test stage and before the LLM
// reviewers ever see the diff (docs/cli.md#policy-rules). The config is read
// from the PR's BASE commit, never from head, so a pull request cannot relax
// its own rules. No config at base: the stage is skipped and nothing in the
// report changes.

const policyConfigPath = ".oxred/policy.toml"

// The rule kinds.
const (
	kindPaired  = "paired"
	kindTitle   = "title"
	kindNewFile = "new_file"
	kindMode    = "mode"
)

// globList is one rule's glob list; the config may write it as a single
// string or as an array of strings. Globs are doublestar patterns: `**`
// crosses `/`, `*` does not.
type globList []string

func (g *globList) UnmarshalTOML(v any) error {
	switch t := v.(type) {
	case string:
		*g = []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return fmt.Errorf("a glob is not a string")
			}
			out = append(out, s)
		}
		*g = out
	default:
		return fmt.Errorf("a glob list must be a string or a list of strings")
	}
	return nil
}

// policyRule is one declared rule. The compiled fields are set by
// parsePolicyConfig; the TOML shape is everything above them.
type policyRule struct {
	ID   string `toml:"id"`
	Kind string `toml:"kind"`
	// When selects the changed paths that trigger the rule; Then the paths
	// that must change with them (paired, new_file).
	When globList `toml:"when"`
	Then globList `toml:"then"`
	// ThenLine is a regex an added line of the diff of a Then-matched path
	// must match (paired, e.g. a cache version bump).
	ThenLine string `toml:"then_line"`
	// Pattern is the regex the PR title must match (title).
	Pattern string `toml:"pattern"`
	// FrontMatter lists the keys an added file must have in its leading
	// YAML front-matter block (new_file).
	FrontMatter []string `toml:"front_matter"`
	// Exempt is a literal marker that, when present in the PR title, skips
	// this rule.
	Exempt string `toml:"exempt"`

	thenLine *regexp.Regexp // compiled ThenLine
	pattern  *regexp.Regexp // compiled Pattern (title)
}

type policyConfig struct {
	Rules []policyRule `toml:"rule"`
}

// policyRuleResult is one rule's outcome in the JSON report (the `policy`
// section): Files names the changed paths that matched the rule's `when`
// globs (for a mode rule, the paths that lost the executable bit), and
// ExemptHint the rule's exempt marker.
type policyRuleResult struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Ok         bool     `json:"ok"`
	Files      []string `json:"files,omitempty"`
	Message    string   `json:"message,omitempty"`
	ExemptHint string   `json:"exempt_hint,omitempty"`
}

// policyFailures counts the failed rules of a report's policy section.
func policyFailures(rules []policyRuleResult) int {
	n := 0
	for _, p := range rules {
		if !p.Ok {
			n++
		}
	}
	return n
}

// policyFailReason is the POLICY_FAIL reason: which rules failed, and the
// test verdict they were added to (a POLICY_FAIL verdict only replaces a test
// verdict that flags nothing, so the kept verdict is named for the record).
func policyFailReason(testVerdict string, rules []policyRuleResult) string {
	var failed []string
	for _, p := range rules {
		if !p.Ok {
			failed = append(failed, p.ID)
		}
	}
	return fmt.Sprintf("%d of %d policy rule(s) failed: %s (test verdict: %s)", len(failed), len(rules), strings.Join(failed, ", "), testVerdict)
}

// policyKeys are the keys of one [[rule]] table; a key outside them is a typo
// that would silently disable the rule it belongs to, so parsing rejects it.
var policyKeys = map[string]bool{
	"id": true, "kind": true, "when": true, "then": true,
	"then_line": true, "pattern": true, "front_matter": true, "exempt": true,
}

// parsePolicyConfig parses and validates .oxred/policy.toml. A config that
// does not parse, names an unknown key, or breaks a rule's shape is an error:
// the run reports ERROR rather than silently skip rules the repository
// declared.
func parsePolicyConfig(data []byte) (*policyConfig, error) {
	var cfg policyConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	top := map[string]any{}
	if err := toml.Unmarshal(data, &top); err == nil {
		for k := range top {
			if k != "rule" {
				return nil, fmt.Errorf("unknown top-level key %q: only [[rule]] tables are known", k)
			}
		}
	}
	var raw struct {
		Rules []map[string]any `toml:"rule"`
	}
	if err := toml.Unmarshal(data, &raw); err == nil {
		for _, r := range raw.Rules {
			for k := range r {
				if !policyKeys[k] {
					return nil, fmt.Errorf("rule %v: unknown key %q", r["id"], k)
				}
			}
		}
	}
	seen := map[string]bool{}
	for i := range cfg.Rules {
		r := &cfg.Rules[i]
		if r.ID == "" {
			return nil, fmt.Errorf("rule %d: id is required", i+1)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("rule %q: duplicate id", r.ID)
		}
		seen[r.ID] = true
		for _, g := range append(append([]string{}, r.When...), r.Then...) {
			if !doublestar.ValidatePattern(g) {
				return nil, fmt.Errorf("rule %q: glob %q is not a valid doublestar pattern", r.ID, g)
			}
		}
		switch r.Kind {
		case kindPaired:
			if len(r.When) == 0 {
				return nil, fmt.Errorf("rule %q: paired needs at least one when glob", r.ID)
			}
			if len(r.Then) == 0 {
				return nil, fmt.Errorf("rule %q: paired needs at least one then glob", r.ID)
			}
			if r.ThenLine != "" {
				re, err := regexp.Compile(r.ThenLine)
				if err != nil {
					return nil, fmt.Errorf("rule %q: then_line: %w", r.ID, err)
				}
				r.thenLine = re
			}
		case kindTitle:
			if r.Pattern == "" {
				return nil, fmt.Errorf("rule %q: title needs a pattern", r.ID)
			}
			re, err := regexp.Compile(r.Pattern)
			if err != nil {
				return nil, fmt.Errorf("rule %q: pattern: %w", r.ID, err)
			}
			r.pattern = re
		case kindNewFile:
			if len(r.When) == 0 {
				return nil, fmt.Errorf("rule %q: new_file needs at least one when glob", r.ID)
			}
			if len(r.Then) == 0 && len(r.FrontMatter) == 0 {
				return nil, fmt.Errorf("rule %q: new_file needs then globs, front_matter keys, or both", r.ID)
			}
		case kindMode:
			// when is optional: without it every changed file keeps its exec bit.
		default:
			return nil, fmt.Errorf("rule %q: unknown kind %q (paired, title, new_file, mode)", r.ID, r.Kind)
		}
	}
	return &cfg, nil
}

// policyStage checks every declared rule against the change set (the paths
// changed between diffBase and head) and the PR title, in config order.
// titleKnown says a title source answered (gh via --pr, or --title): without
// it an empty title is no title at all, the title rules report as skipped and
// exempt markers cannot fire.
func policyStage(ctx context.Context, repo string, diffBase, head string, changes []change, title string, titleKnown bool, bl *blobs, cfg *policyConfig) ([]policyRuleResult, error) {
	out := make([]policyRuleResult, 0, len(cfg.Rules))
	for _, rule := range cfg.Rules {
		res := policyRuleResult{ID: rule.ID, Kind: rule.Kind, ExemptHint: rule.Exempt}
		if rule.Exempt != "" && strings.Contains(title, rule.Exempt) {
			res.Ok = true
			res.Message = "exempted: the PR title carries the marker " + rule.Exempt
			out = append(out, res)
			continue
		}
		var err error
		switch rule.Kind {
		case kindPaired:
			err = checkPaired(ctx, repo, diffBase, head, changes, rule, &res)
		case kindTitle:
			err = checkTitle(changes, title, titleKnown, rule, &res)
		case kindNewFile:
			err = checkNewFile(ctx, bl, head, changes, rule, &res)
		case kindMode:
			err = checkMode(ctx, repo, diffBase, head, rule, &res)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

// checkPaired: a changed path matching a `when` glob requires some changed
// path to match a `then` glob; with a then_line, the Then-matched path's diff
// must add a line the regex matches (a cache version bump, for one).
func checkPaired(ctx context.Context, repo string, diffBase, head string, changes []change, rule policyRule, res *policyRuleResult) error {
	matched := matchedPaths(rule.When, changes)
	if len(matched) == 0 {
		res.Ok, res.Message = true, "not triggered: no changed path matches the when globs"
		return nil
	}
	res.Files = matched
	thenMatched := matchedPaths(rule.Then, changes)
	if len(thenMatched) == 0 {
		res.Message = fmt.Sprintf("%d changed path(s) match the when globs but no changed path matches the then globs [%s]", len(matched), strings.Join(rule.Then, ", "))
		return nil
	}
	if rule.thenLine != nil {
		found := false
		for _, p := range thenMatched {
			hunks, err := diffHunks(ctx, repo, diffBase, head, p)
			if err != nil {
				return err
			}
			for _, h := range hunks {
				for _, ln := range h.New {
					if rule.thenLine.MatchString(ln) {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			res.Message = fmt.Sprintf("the change matching the then globs [%s] must add a line matching %s", strings.Join(rule.Then, ", "), rule.thenLine.String())
			return nil
		}
	}
	res.Ok = true
	res.Message = fmt.Sprintf("%d changed path(s) match the when globs; the then requirement is met", len(matched))
	return nil
}

// checkTitle: the PR title must match the rule's pattern, optionally only
// when a `when` glob changed. Without a title source the rule reports as
// skipped: there is no title to judge.
func checkTitle(changes []change, title string, titleKnown bool, rule policyRule, res *policyRuleResult) error {
	if len(rule.When) > 0 {
		matched := matchedPaths(rule.When, changes)
		if len(matched) == 0 {
			res.Ok, res.Message = true, "not triggered: no changed path matches the when globs"
			return nil
		}
		res.Files = matched
	}
	if !titleKnown {
		res.Ok, res.Message = true, "skipped: no PR title (a --pr N run resolves it, or pass --title)"
		return nil
	}
	if !rule.pattern.MatchString(title) {
		res.Message = fmt.Sprintf("the PR title %q does not match %s", title, rule.pattern.String())
		return nil
	}
	res.Ok = true
	res.Message = "the PR title matches the pattern"
	return nil
}

// checkNewFile: an added file matching a `when` glob requires the `then`
// paths to change too, and must carry the `front_matter` keys in its leading
// YAML front-matter block.
func checkNewFile(ctx context.Context, bl *blobs, head string, changes []change, rule policyRule, res *policyRuleResult) error {
	var added []string
	for _, c := range changes {
		if c.Status != 'A' {
			continue
		}
		for _, g := range rule.When {
			if ok, err := doublestar.Match(g, c.Path); err == nil && ok {
				added = append(added, c.Path)
				break
			}
		}
	}
	sort.Strings(added)
	if len(added) == 0 {
		res.Ok, res.Message = true, "not triggered: no added file matches the when globs"
		return nil
	}
	res.Files = added
	var probs []string
	if len(rule.Then) > 0 && len(matchedPaths(rule.Then, changes)) == 0 {
		probs = append(probs, fmt.Sprintf("the added file(s) require a change matching the then globs [%s]", strings.Join(rule.Then, ", ")))
	}
	if len(rule.FrontMatter) > 0 {
		for _, p := range added {
			content, ok := bl.get(ctx, head, p)
			if !ok {
				probs = append(probs, fmt.Sprintf("%s: the added file has no content at head", p))
				continue
			}
			have := map[string]bool{}
			for _, k := range frontMatterKeys(content) {
				have[k] = true
			}
			var missing []string
			for _, k := range rule.FrontMatter {
				if !have[k] {
					missing = append(missing, k)
				}
			}
			if len(missing) > 0 {
				probs = append(probs, fmt.Sprintf("%s lacks the front-matter key(s) %s", p, strings.Join(missing, ", ")))
			}
		}
	}
	if len(probs) > 0 {
		res.Message = strings.Join(probs, "; ")
		return nil
	}
	res.Ok = true
	res.Message = "the added file(s) satisfy the rule"
	return nil
}

// checkMode: a changed file must not lose its executable bit (a 100755 =>
// 100644 mode change in `git diff --summary`). Without `when` globs this
// covers every changed file; with them, only the matching ones.
func checkMode(ctx context.Context, repo string, diffBase, head string, rule policyRule, res *policyRuleResult) error {
	losses, err := modeLosses(ctx, repo, diffBase, head)
	if err != nil {
		return err
	}
	if len(rule.When) > 0 {
		var kept []string
		for _, p := range losses {
			for _, g := range rule.When {
				if ok, err := doublestar.Match(g, p); err == nil && ok {
					kept = append(kept, p)
					break
				}
			}
		}
		losses = kept
	}
	if len(losses) == 0 {
		res.Ok, res.Message = true, "no changed file lost its executable bit"
		return nil
	}
	res.Files = losses
	res.Message = fmt.Sprintf("%d changed file(s) lost the executable bit (100755 => 100644)", len(losses))
	return nil
}

// matchedPaths returns the changed paths matching any glob, ascending.
func matchedPaths(globs globList, changes []change) []string {
	var out []string
	for _, c := range changes {
		for _, g := range globs {
			if ok, err := doublestar.Match(g, c.Path); err == nil && ok {
				out = append(out, c.Path)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// frontMatterKeys returns the keys of a file's leading YAML front-matter
// block: the `key:` names between a leading `---` line and the closing `---`
// (or `...`, or end of file). Indented lines (nested keys) do not count.
func frontMatterKeys(content []byte) []string {
	lines := strings.Split(string(content), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return nil
	}
	var keys []string
	for _, ln := range lines[1:] {
		ln = strings.TrimRight(ln, "\r")
		if ln == "---" || ln == "..." {
			break
		}
		k, _, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" || strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") || strings.HasPrefix(k, "#") {
			continue
		}
		keys = append(keys, k)
	}
	return keys
}

// modeChange is one `mode change` line of `git diff --summary`.
var modeChange = regexp.MustCompile(`^mode change ([0-7]{6}) => ([0-7]{6}) (.+)$`)

// modeLosses returns the paths whose mode change in diffBase..head loses the
// executable bit (100755 => 100644 and friends), ascending.
func modeLosses(ctx context.Context, repo, diffBase, head string) ([]string, error) {
	b, err := gitCmd(ctx, repo, "diff", "--summary", "--no-renames", diffBase, head)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ln := range strings.Split(string(b), "\n") {
		m := modeChange.FindStringSubmatch(strings.TrimSpace(ln))
		if m == nil {
			continue
		}
		oldMode, err1 := strconv.ParseInt(m[1], 8, 64)
		newMode, err2 := strconv.ParseInt(m[2], 8, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if oldMode&0o100 != 0 && newMode&0o100 == 0 {
			out = append(out, m[3])
		}
	}
	sort.Strings(out)
	return out, nil
}

// policy runs the policy stage: .oxred/policy.toml from the base commit (a
// PR cannot relax its own rules by changing it at head), checked on the same
// base and head as the test stage. No config at base: the stage is skipped
// and nothing in the report changes. A config that does not parse or validate
// is an error like any other, reported as ERROR.
func (r *runner) policy(ctx context.Context) error {
	b, ok := r.rc.bl.get(ctx, r.rc.base, policyConfigPath)
	if !ok {
		return nil
	}
	cfg, err := parsePolicyConfig(b)
	if err != nil {
		return fmt.Errorf("%s at %s: %w", policyConfigPath, r.rc.base, err)
	}
	results, err := policyStage(ctx, r.rc.repo, r.rc.mb, r.rc.head, r.changes, r.rc.opt.title, r.rc.opt.titleSet, r.rc.bl, cfg)
	if err != nil {
		return err
	}
	okAll := policyFailures(results) == 0
	r.rep.Policy = results
	r.rep.PolicyOK = &okAll
	return nil
}
