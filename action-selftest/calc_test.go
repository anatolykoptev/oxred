// SPDX-License-Identifier: Apache-2.0

package calc

import "testing"

// TestAdd is the fixture's pre-existing test: it passes at the merge-base
// and must keep passing at head, so the self-test's head commits never
// trip the REGRESSION gate.
func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}
