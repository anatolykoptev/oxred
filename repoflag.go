// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
)

var ownerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9._-]+$`)

// repoNotAPath: --repo names a local checkout, never a GitHub OWNER/NAME.
// A value shaped like OWNER/NAME that is not a directory under the cwd would
// otherwise fail later as a confusing chdir error on a made-up path; this
// returns the usage message for it, or "" for anything else (a real directory
// of that shape still works).
func repoNotAPath(v string) string {
	if !ownerNameRe.MatchString(v) {
		return ""
	}
	if st, err := os.Stat(v); err == nil && st.IsDir() {
		return ""
	}
	return "--repo takes a local git checkout path, not a GitHub OWNER/NAME (" + v + "): pass the checkout directory, e.g. --repo ~/src/NAME"
}
