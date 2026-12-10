// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"
)

// --repo OWNER/NAME is a usage error that says to pass a path; it must not
// reach the clone as a joined cwd path.
// Mutation: drop the repoNotAPath check in main.go and this fails by
// assertion (the run fails later with a different code and message).
func TestRepoOwnerNameIsUsageError(t *testing.T) {
	var out, errb bytes.Buffer
	code := realMain([]string{"--pr", "1", "--repo", "someowner/some-repo"}, &out, &errb)
	if code != exitCodes["USAGE"] || !strings.Contains(errb.String(), "local git checkout path") {
		t.Errorf("code %d stderr %q, want USAGE naming a local path", code, errb.String())
	}
}

func TestRepoNotAPathCases(t *testing.T) {
	dir := t.TempDir()
	for v, wantMsg := range map[string]bool{
		"a/b": true, "anatolykoptev/oxdrum-site": true,
		".": false, dir: false, "./a/b": false, "../x": false, "/abs/a/b": false, "plain": false,
	} {
		if got := repoNotAPath(v) != ""; got != wantMsg {
			t.Errorf("repoNotAPath(%q) message=%v, want %v", v, got, wantMsg)
		}
	}
}
