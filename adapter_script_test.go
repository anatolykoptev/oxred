// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

// tsNeedsFallback keys on the parser's exit status alone, never on the stderr
// text: the two statuses that name a repairable gap (typescript does not
// resolve, or has no JS compiler API) provision the pinned install, while a
// load failure or invalid UTF-8 (exit 3) does not -- even when that failure's
// own message happens to carry the "has no JS compiler API" phrase.
// Mutation: restore the stderr-text match this status-only decision replaced
// (pr.Exit == 3 && strings.Contains(string(pr.Stderr), "has no JS compiler API"))
// and the third row turns RED BY ASSERTION: a load failure whose message
// carries the phrase would wrongly provision the pinned install.
func TestTsNeedsFallbackDecidesByStatusNotText(t *testing.T) {
	for _, c := range []struct {
		name string
		pr   procResult
		want bool
	}{
		{"unresolvable provisions", procResult{Exit: tsExitUnresolvable}, true},
		{"no compiler API provisions", procResult{Exit: tsExitNoCompilerAPI}, true},
		{"load failure carrying the phrase does not", procResult{Exit: 3, Stderr: []byte("typescript at /x failed to load: has no JS compiler API")}, false},
		{"plain exit 3 does not", procResult{Exit: 3, Stderr: []byte("x")}, false},
		{"success does not", procResult{Exit: 0}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := tsNeedsFallback(c.pr); got != c.want {
				t.Errorf("tsNeedsFallback(%+v) = %v, want %v", c.pr, got, c.want)
			}
		})
	}
}
