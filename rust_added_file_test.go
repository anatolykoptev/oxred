// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

// A function in a file the change adds gets the same named stub as one added
// to an existing file: the new test imports it, so reverting the file (or the
// `pub mod` line) cannot build, and only the stub proves the test reaches the
// function. Mutation: dropping the added-file rust case in fineRevert leaves
// every revert a build error and this ends BUILD_ONLY.
func TestRustAddedFileFunctionStubRed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub fn unchanged(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/lib.rs":  "pub mod util;\n\npub fn unchanged(x: i32) -> i32 {\n    x + 1\n}\n",
		"src/util.rs": "pub fn double(x: i32) -> i32 {\n    x * 2\n}\n",
		"tests/it.rs": "use fx::util::double;\n\n#[test]\nfn added_file_guards() {\n    assert_eq!(double(2), 4);\n}\n",
	})
	r := f.run("--max-mutants", "1")
	expect(t, r, "RED", map[string]string{"added_file_guards": vRed})
}
