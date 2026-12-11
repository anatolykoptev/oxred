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

// stubGH puts a gh on PATH that answers `pr view` with a recorded base commit
// that has fallen behind, and `api` (the base branch's tip) with apiAnswer
// (or a failure when apiAnswer is empty).
func stubGH(t *testing.T, apiAnswer string) {
	t.Helper()
	bin := t.TempDir()
	api := "exit 1"
	if apiAnswer != "" {
		api = "echo '" + apiAnswer + "'"
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = api ]; then\n" +
		"  case \"$2\" in repos/upstream/widget/git/ref/heads/main) " + api + " ;; *) exit 1 ;; esac\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo '{\"baseRefName\":\"main\",\"baseRefOid\":\"stale1\",\"headRefOid\":\"h1\",\"url\":\"https://github.com/upstream/widget/pull/7\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A --pr run takes the current tip of the PR's base branch, not gh's recorded
// baseRefOid: the policy stage reads .oxred/policy.toml at the base, and a base
// that lags the branch applies an old policy. Reverting baseTip to
// baseRefOid makes this fail by assertion (base is "stale1").
func TestPRRunTakesTheBaseBranchTip(t *testing.T) {
	stubGH(t, `{"object":{"sha":"tip1"}}`)
	o := &options{pr: 7, repo: t.TempDir()}
	base, head, err := resolveRefs(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if base != "tip1" || head != "h1" {
		t.Errorf("resolveRefs = %q %q, want base tip1 (the branch tip, not the recorded stale1) and head h1", base, head)
	}
}

// When the tip cannot be read the run ends as an environment error naming the
// stale base; it never falls back to baseRefOid silently.
func TestPRRunDoesNotFallBackToTheStaleBase(t *testing.T) {
	for name, answer := range map[string]string{"gh api fails": "", "no sha in the answer": `{"object":{}}`} {
		t.Run(name, func(t *testing.T) {
			stubGH(t, answer)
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
