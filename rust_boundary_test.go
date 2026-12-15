// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

// A pure deletion is test-side only when the gap lies inside one test extent:
// a statement deleted right before an inline test module (the row after the
// gap is the module's first row) or right after one is production, and its
// revert must be tried. Mutation: restoring the either-neighbour rule
// (rowIn(NewStart) || rowIn(NewStart+1)) classifies the first and last gaps
// as test-side and fails here.
func TestRustDeletionAtTestBoundaryIsProduction(t *testing.T) {
	rows := [][2]int{{10, 20}}
	for _, c := range []struct {
		newStart int
		want     bool
	}{
		{9, false},  // gap between rows 9 and 10: just before the module
		{10, true},  // inside, after the module's first row
		{15, true},  // inside
		{19, true},  // between the last two rows
		{20, false}, // gap after the module's last row
		{0, false},  // top of the file
	} {
		if got := rustHunkInTests(hunk{NewStart: c.newStart}, rows); got != c.want {
			t.Errorf("deletion after row %d: in tests = %v, want %v", c.newStart, got, c.want)
		}
	}
}
