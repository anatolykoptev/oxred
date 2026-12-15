// SPDX-License-Identifier: Apache-2.0

package main

// The policy stage: repo-declared paired-change rules in .oxred/policy.toml,
// checked mechanically before the LLM reviewers see the PR. The config is
// read from the base commit (never the head), so a PR cannot relax its own
// rules; no file at base means the stage is skipped and nothing in the report
// changes. A config that does not parse is a run error: a repo whose policy
// file is broken must not pass silently.
//
// A failed rule turns a run that flags nothing (RED, NO_PROD_CHANGE,
// UNSUPPORTED, INCONCLUSIVE) into POLICY_FAIL (exit 22). Every other verdict
// is already nonzero and flagging, so it is kept as it is and the
// failure is recorded as policy_ok: false plus the policy section; the
// history counts it in policy_failures for `oxred stats`.

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v3"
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
	TestWrapper []string     `toml:"test_wrapper"`
	Rules       []policyRule `toml:"rules"`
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

// kindFields is the config fields each rule kind reads.
var kindFields = map[string]struct{ when, then, thenLine, pattern, frontMatter bool }{
	"paired":   {when: true, then: true, thenLine: true},
	"title":    {when: true, pattern: true},
	"new_file": {when: true, then: true, frontMatter: true},
	"mode":     {when: true},
}

// parsePolicyConfig parses and validates the config: every id present and
// unique, a known kind with its required fields, and every glob and regex
// compiled up front, so a broken rule is a config error and never a surprise
// mid-check.
func parsePolicyConfig(src []byte) (*policyConfig, error) {
	var cfg policyConfig
	md, err := toml.Decode(string(src), &cfg)
	if err != nil {
		return nil, err
	}
	// A key the config struct does not know ([[rule]] for [[rules]], a
	// misspelled field) must not turn into "no rules": it is a config error.
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown key(s) %s (a rule table is [[rules]]; fields: id, kind, when, then, then_line, pattern, front_matter, exempt)", strings.Join(keys, ", "))
	}
	if md.IsDefined("test_wrapper") {
		w := cfg.TestWrapper
		if len(w) == 0 || !fs.ValidPath(w[0]) || w[0] == "." {
			return nil, fmt.Errorf("test_wrapper must start with a repository-relative file path")
		}
		for _, arg := range w {
			if strings.ContainsRune(arg, 0) {
				return nil, fmt.Errorf("test_wrapper arguments cannot contain NUL")
			}
		}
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
		allow, known := kindFields[r.Kind]
		if !known {
			return nil, fmt.Errorf("%s: unknown kind %q (paired, title, new_file, mode)", where, r.Kind)
		}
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
		}
		// A field the rule's kind does not read would be accepted and do
		// nothing: reject it instead.
		for name, set := range map[string]bool{
			"when": len(r.When) > 0 && !allow.when, "then": len(r.Then) > 0 && !allow.then,
			"then_line": r.ThenLine != "" && !allow.thenLine, "pattern": r.Pattern != "" && !allow.pattern,
			"front_matter": len(r.FrontMatter) > 0 && !allow.frontMatter,
		} {
			if set {
				return nil, fmt.Errorf("%s: %s does not apply to a %s rule", where, name, r.Kind)
			}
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
	src, ok, err := r.policyConfigAtBase(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	cfg, err := parsePolicyConfig(src)
	if err != nil {
		return fmt.Errorf("%s at the base commit: %w", policyConfigPath, err)
	}
	r.rc.testWrapper = cfg.TestWrapper
	if len(cfg.Rules) == 0 {
		return nil // an empty ruleset behaves like no file
	}
	res, err := r.checkPolicy(ctx, cfg)
	if err != nil {
		return err
	}
	r.rep.Policy = res
	okAll := len(r.rep.policyFailed()) == 0
	r.rep.PolicyOK = &okAll
	return nil
}

// policyConfigAtBase reads the policy file at the base commit. A path that is
// not in the base tree is "no policy"; a failed tree lookup or blob read is an
// error, never a silent skip of the stage.
func (r *runner) policyConfigAtBase(ctx context.Context) ([]byte, bool, error) {
	return r.rc.baseFile(ctx, policyConfigPath)
}

// Read a literal tree entry, never a path in the PR checkout.
func (rc *runCtx) baseFile(ctx context.Context, path string) ([]byte, bool, error) {
	ls, err := gitCmd(ctx, rc.repo, "--literal-pathspecs", "ls-tree", "-z", "--full-tree", rc.base, "--", path)
	if err != nil {
		return nil, false, fmt.Errorf("%s at the base commit: %w", path, err)
	}
	if len(ls) == 0 {
		return nil, false, nil
	}
	if !strings.HasPrefix(string(ls), "100644 blob ") && !strings.HasPrefix(string(ls), "100755 blob ") {
		return nil, false, fmt.Errorf("%s at the base commit must be a regular file", path)
	}
	src, err := gitCmd(ctx, rc.repo, "cat-file", "blob", rc.base+":"+path)
	if err != nil {
		return nil, false, fmt.Errorf("%s at the base commit: %w", path, err)
	}
	return src, true, nil
}

// Pin the executable outside the changing tree, in the sandbox's read-only out/.
func (rc *runCtx) prepareWrapper(ctx context.Context) error {
	if len(rc.testWrapper) == 0 {
		return nil
	}
	src, ok, err := rc.baseFile(ctx, rc.testWrapper[0])
	if err != nil {
		return err
	}
	if !ok {
		rc.testWrapper = nil
		return nil
	}
	dst := filepath.Join(rc.out, "test-wrapper")
	if err := os.WriteFile(dst, src, 0o500); err != nil {
		return err
	}
	rc.testWrapper[0] = dst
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
// globs changed. oxred knows the title from --pr or --title; without one the
// rule is skipped, not failed.
func (r *runner) checkTitle(rule *policyRule, paths []string) (bool, []string, string) {
	if len(rule.When) > 0 && len(matchGlobs(rule.When, paths)) == 0 {
		return true, nil, "no changed file matches the trigger globs; the title rule does not apply"
	}
	if r.rc.opt.prTitle == "" {
		return true, nil, "skipped: no PR title (--pr resolves it, a --base/--head run passes --title)"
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
// not lose its executable bit (100755 to 100644), including a file that is
// renamed and loses it in the same change: the destination path is what the
// when globs scope.
func (r *runner) checkMode(ctx context.Context, rule *policyRule) (bool, []string, string, error) {
	out, err := gitCmd(ctx, r.rc.repo, "diff", "--raw", "-z", "--find-renames", "--no-ext-diff", "--no-color", r.rc.mb, r.rc.head)
	if err != nil {
		return false, nil, "", err
	}
	var lost []string
	for _, c := range parseRawModeChanges(out) {
		if c.old == "100755" && c.new == "100644" && globMatchesAny(rule.When, c.path) {
			lost = append(lost, c.path)
		}
	}
	if len(lost) > 0 {
		return false, lost, fmt.Sprintf("file(s) lost the executable bit: %s", strings.Join(lost, ", ")), nil
	}
	return true, nil, "", nil
}

// rawChange is one entry of `git diff --raw -z`: both modes and the path the
// change ends at (the destination of a rename or copy).
type rawChange struct{ old, new, path string }

// parseRawModeChanges parses `git diff --raw -z` output: per entry a
// ":oldmode newmode oldsha newsha status" field, then one NUL-terminated path
// (two for a rename or copy: source, destination).
func parseRawModeChanges(out []byte) []rawChange {
	f := strings.Split(string(out), "\x00")
	var cs []rawChange
	for i := 0; i < len(f); i++ {
		if !strings.HasPrefix(f[i], ":") {
			continue
		}
		meta := strings.Fields(f[i][1:])
		if len(meta) < 5 {
			continue
		}
		n := 1
		if st := meta[4]; st[0] == 'R' || st[0] == 'C' {
			n = 2
		}
		if i+n >= len(f) {
			break
		}
		cs = append(cs, rawChange{old: meta[0], new: meta[1], path: f[i+n]})
		i += n
	}
	return cs
}

// frontMatterKeys returns the top-level keys of a file's leading YAML
// front-matter block: a "---" line, one YAML mapping, and a closing "---"
// line. A block without its closing delimiter, one that is not valid YAML,
// holds more than one document or is not a mapping gives no keys. The block
// is read as a node tree, never decoded into values, so aliases are not
// expanded and no key comparison runs.
func frontMatterKeys(content []byte) map[string]bool {
	lines := strings.Split(string(content), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return nil
	}
	for i, ln := range lines[1:] {
		if strings.TrimRight(ln, "\r") != "---" {
			continue
		}
		dec := yaml.NewDecoder(strings.NewReader(strings.Join(lines[1:i+1], "\n")))
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
			return nil
		}
		var extra yaml.Node
		if err := dec.Decode(&extra); err != io.EOF {
			return nil
		}
		m := doc.Content[0]
		keys := make(map[string]bool, len(m.Content)/2)
		for j := 0; j+1 < len(m.Content); j += 2 {
			if k := m.Content[j]; k.Kind == yaml.ScalarNode {
				keys[k.Value] = true
			}
		}
		return keys
	}
	return nil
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

// policyFailed lists the ids of the rules that failed: the one place that
// defines a policy failure, which policy_ok, the verdict, its reason and the
// history count all read.
func (rep *report) policyFailed() []string {
	var ids []string
	for _, p := range rep.Policy {
		if !p.OK {
			ids = append(ids, p.ID)
		}
	}
	return ids
}
