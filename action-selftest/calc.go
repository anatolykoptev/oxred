// SPDX-License-Identifier: Apache-2.0

// Package calc is the fixture of the action self-test
// (.github/workflows/action-selftest.yml): the workflow rewrites this
// module into a scripted head commit to produce a RED case (a change the
// new test pins) and a NOT_RED case (a change no test notices).
package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return a + b }
