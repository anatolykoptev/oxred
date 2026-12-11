// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubGH puts a gh on PATH that answers `pr view` with the base branch name
// and a recorded base commit that has fallen behind, and `api` for the
// branch's escaped ref path with apiAnswer (any other path, or an empty
// apiAnswer, fails).
func stubGH(t *testing.T, branch, escapedPath, apiAnswer string) {
	t.Helper()
	bin := t.TempDir()
	api := "exit 1"
	if apiAnswer != "" {
		api = "echo '" + apiAnswer + "'"
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = api ]; then\n" +
		"  case \"$2\" in repos/upstream/widget/git/ref/heads/" + escapedPath + ") " + api + " ;; *) exit 1 ;; esac\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo '{\"baseRefName\":\"" + branch + "\",\"baseRefOid\":\"stale1\",\"headRefOid\":\"h1\",\"url\":\"https://github.com/upstream/widget/pull/7\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A --pr run takes the current tip of the PR's base branch, not gh's recorded
// baseRefOid: the policy stage reads .oxred/policy.toml at the base, and a base
// that lags the branch applies an old policy. Reverting baseTip to
// baseRefOid makes this fail by assertion (base is "stale1"). A branch name
// with a URL delimiter is sent escaped, segment by segment.
func TestPRRunTakesTheBaseBranchTip(t *testing.T) {
	for _, c := range []struct{ branch, escaped string }{
		{"main", "main"},
		{"release/2.x", "release/2.x"},
		{"rel#2/x?y", "rel%232/x%3Fy"},
	} {
		t.Run(c.branch, func(t *testing.T) {
			stubGH(t, c.branch, c.escaped, `{"ref":"refs/heads/`+c.branch+`","object":{"sha":"tip1"}}`)
			base, head, err := resolveRefs(context.Background(), &options{pr: 7, repo: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if base != "tip1" || head != "h1" {
				t.Errorf("resolveRefs = %q %q, want base tip1 (the branch tip, not the recorded stale1) and head h1", base, head)
			}
		})
	}
}

// When the tip cannot be read, or the answer is for another ref, the run ends
// as an environment error naming the base; it never falls back to baseRefOid
// silently.
func TestPRRunDoesNotFallBackToTheStaleBase(t *testing.T) {
	for name, answer := range map[string]string{
		"gh api fails":         "",
		"no sha in the answer": `{"ref":"refs/heads/main","object":{}}`,
		"answer for a sibling": `{"ref":"refs/heads/main2","object":{"sha":"tip1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			stubGH(t, "main", "main", answer)
			base, _, err := resolveRefs(context.Background(), &options{pr: 7, repo: t.TempDir()})
			if err == nil || base != "" {
				t.Fatalf("resolveRefs = %q, %v; want an error and no base", base, err)
			}
			var ee *envError
			if !errors.As(err, &ee) || !strings.Contains(ee.msg, "base") {
				t.Errorf("error = %v, want an envError that names the base", err)
			}
		})
	}
}
