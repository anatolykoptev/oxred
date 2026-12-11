// SPDX-License-Identifier: Apache-2.0

package main

// The mixed-diff verdict of a Rust crate: a production file and a test file
// both change, so the change has production paths to guard and the adapter
// runs. The new test guards nothing here (assert_eq!(2, 2) passes on the
// reverted code too), so the run is NOT_RED. Before #96 this mixed diff was
// UNSUPPORTED; the adapter registration and the testFileRe classification now
// make it a run the revert ladder decides.
//
// The test module's declaration (`#[cfg(test)] mod foo_tests;`) sits in the
// BASE lib.rs, never in the head change: that declaration is outside the
// head file's test module, so the Rust hunk revert would still revert a
// declaration added by the head and orphan the test file — a revert that
// builds but collects no id for it.
// Mutation: dropping the rust case from testAdapterFor returns UNSUPPORTED;
// the test guards nothing, so both reverts leave it passing and the NOT_RED
// rests on the adapter running at all.

import "testing"

func TestRustMixedDiffNotGuarding(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/lib.rs": "pub mod foo;\n\n#[cfg(test)]\nmod foo_tests;\n",
		"src/foo.rs": "pub fn abs(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
	}, map[string]string{
		"src/foo.rs":       "pub fn abs(x: i32) -> i32 {\n    x\n}\n",
		"src/foo_tests.rs": "#[cfg(test)]\nmod tests {\n    #[test]\n    fn abs_positive() {\n        assert_eq!(2, 2);\n    }\n}\n",
	})
	r := f.run()
	expect(t, r, "NOT_RED", map[string]string{"foo_tests::tests::abs_positive": vNotRed})
	if r.ExitCode != 10 {
		t.Errorf("exit %d, want 10", r.ExitCode)
	}
}
