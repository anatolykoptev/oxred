// SPDX-License-Identifier: Apache-2.0

package main

// Rust adapter self-tests: the lexer's table and the fixture crate's parse
// at unit level, and the fixture crate end to end. The end-to-end run needs
// cargo; like the cgo gate in selftest_test.go it is fatal in CI and skipped
// elsewhere, with the reason named.

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ---- the lexer -------------------------------------------------------------------

// Every trap the Rust lexer must survive, asserted by name: a raw string's
// quoted #[test] is data, a nested comment closes at its own end, a lifetime
// is not a char literal, attributes stack and carry arguments, and a
// `const fn` is one function item, not a const.
func TestRustScan(t *testing.T) {
	const blob = `// #[test] fn not_a_test_line() {}
/* outer /* inner */ #[test] fn not_a_test_comment() {} */
#[test]
fn plain() {}

#[tokio::test]
async fn tokio_test() {}

#[rstest]
#[case(1, "a")]
#[case(2, "b")]
fn rstested(x: u32) {}

#[test]
#[should_panic]
fn stacked_after() {}

#[cfg(test)]
fn cfg_not_a_marker() {}

#[cfg(feature = "x")]
#[test]
fn marker_after_cfg() {}

const S: &str = r#"#[test] fn fake_raw() {}"#;
const T: &str = r"#[test] fn fake_plain() {}";
const U: &str = br#"#[test] fn fake_byte_raw() {}"#;
const B: u8 = b'z';
const BS: &str = b"bytes";

fn lifetimes<'a, T: Clone>(x: &'a T) -> &'a T {
	let c = 'y';
	let esc = '\\';
	let uni = '\u{78}';
	let brace = '}';
	x
}

const fn const_fn() -> u32 { 1 }
const K: u32 = 1;

#[cfg(test)]
mod inner {
	#[test]
	fn nested_mod() {}

	mod deeper {
		#[test]
		fn deeper_mod() {}
	}
}
`
	out := rustScan([]byte(blob))
	got := map[string]bool{}
	for _, tst := range out.tests {
		got[tst.name] = true
	}
	for _, n := range []string{"plain", "tokio_test", "rstested", "stacked_after", "marker_after_cfg", "inner::nested_mod", "inner::deeper::deeper_mod"} {
		if !got[n] {
			t.Errorf("test %q missing; found %v", n, got)
		}
	}
	for _, n := range []string{"not_a_test_line", "not_a_test_comment", "cfg_not_a_marker", "fake_raw", "fake_plain", "fake_byte_raw"} {
		if got[n] {
			t.Errorf("%q must not scan as a test", n)
		}
	}
	helpers := map[string]bool{}
	constFn := 0
	for _, it := range out.items {
		helpers[it.name] = true
		if it.name == "const_fn" {
			constFn++
		}
	}
	for _, n := range []string{"S", "T", "U", "B", "BS", "K", "lifetimes", "const_fn"} {
		if !helpers[n] {
			t.Errorf("helper %q missing", n)
		}
	}
	if constFn != 1 {
		t.Errorf("const fn counted %d times, want 1", constFn)
	}
}

func TestRustModulePrefix(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"src/lib.rs", ""},
		{"src/main.rs", ""},
		{"src/tests.rs", "tests"},
		{"src/foo.rs", "foo"},
		{"src/foo/mod.rs", "foo"},
		{"src/foo/bar.rs", "foo::bar"},
		{"src/tests/util.rs", "tests::util"},
		{"crates/fx/src/foo.rs", "foo"},
		{"src/bin/tool.rs", ""},
		{"src/bin/tool/util.rs", "util"},
		{"src/bin/tool/main.rs", ""},
		{"tests/it.rs", ""},
		{"tests/it/util.rs", "util"},
		{"tests/it/main.rs", ""},
		{"tests/common/mod.rs", "common"},
	} {
		if got := rustModulePrefix(tc.path); got != tc.want {
			t.Errorf("rustModulePrefix(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestRustRunArgsSelectsMappedTargets(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Cargo.toml"), []byte("[package]\nname = \"fx\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := rustRunArgs(root, []string{"tests::a", "it"}, [][]string{{"--lib"}, {"--test", "it"}}, true)
	want := []string{"test", "-p", "fx", "--lib", "--test", "it", "--no-fail-fast", "--", "--exact", "tests::a", "it"}
	if !slices.Equal(got, want) {
		t.Fatalf("rustRunArgs filtered = %v, want %v", got, want)
	}
	got = rustRunArgs(root, nil, nil, false)
	want = []string{"test", "-p", "fx", "--tests", "--no-fail-fast"}
	if !slices.Equal(got, want) {
		t.Fatalf("rustRunArgs unfiltered = %v, want %v", got, want)
	}
}

// The fixture crate's test file, parsed the way the runner parses it: the
// file module's tests by bare name, helpers hashed, the extent starting on
// the attribute line, comments blanked in Code.
func TestRustParseFixture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "rust_crate", "src", "tests.rs"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := rustAdapter{}.parse(context.Background(), nil, "src/tests.rs", b)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]testDecl{}
	for _, tst := range p.Tests {
		byName[tst.Name] = tst
	}
	if _, ok := byName["fake"]; ok {
		t.Error("the #[test] quoted inside the raw string parsed as a test")
	}
	guard, ok := byName["tests::guard_counts_letters"]
	if !ok {
		t.Fatalf("guard test missing; got %v", byName)
	}
	if !slices.Contains(guard.Refs, "classify_word") {
		t.Errorf("guard refs lack classify_word: %v", guard.Refs)
	}
	if p.Code == nil {
		t.Fatal("Code not masked: the comment ranges were not trusted")
	}
	rows := strings.Split(string(b), "\n")
	if !strings.Contains(rows[guard.Start-1], "#[test]") {
		t.Errorf("guard extent starts at %q, want the #[test] line", rows[guard.Start-1])
	}
	if !strings.Contains(rows[guard.End-1], "}") {
		t.Errorf("guard extent ends at %q, want the closing brace", rows[guard.End-1])
	}
	helpers := map[string]bool{}
	for n := range p.Helpers {
		helpers[n] = true
	}
	for _, n := range []string{"is_letter", "first"} {
		if !helpers[n] {
			t.Errorf("helper %q missing from the parse", n)
		}
	}
	for i, ln := range rows {
		if strings.Contains(ln, "/* A nested") {
			if strings.TrimSpace(p.Code[i]) != "" {
				t.Errorf("nested comment row %d not blanked: %q", i+1, p.Code[i])
			}
			break
		}
	}
}

func TestOrderRustMutantsPrefersNamedStubs(t *testing.T) {
	r := &runner{targets: []*target{{tr: &testReport{
		body: "let (_, servers, _) = parse_mount(&args).unwrap(); start_servers(servers).await;",
		file: "src/session.rs",
	}}}}
	in := []mutant{
		{id: "hunk src/session.rs@20", file: "src/session.rs"},
		{id: "stub unrelated", file: "src/lib.rs"},
		{id: "stub start_servers", file: "src/session.rs"},
		{id: "stub parse", file: "src/session.rs"},
	}
	got := r.orderRustMutantsFor(append([]mutant(nil), in...), r.targets)
	var order []string
	for _, m := range got {
		order = append(order, m.id)
	}
	want := []string{"stub start_servers", "stub parse", "stub unrelated", "hunk src/session.rs@20"}
	if !slices.Equal(order, want) {
		t.Fatalf("orderRustMutants = %v, want %v", order, want)
	}
}

func TestOrderRustMutantsForOpenTargets(t *testing.T) {
	r := &runner{}
	open := []*target{{tr: &testReport{
		body: "let rows = render_status(&status);",
		file: "src/session.rs",
	}}}
	in := []mutant{
		{id: "stub start_servers", file: "src/session.rs"},
		{id: "stub render_status", file: "src/session.rs"},
	}
	got := r.orderRustMutantsFor(append([]mutant(nil), in...), open)
	if got[0].id != "stub render_status" {
		t.Fatalf("first open-target mutant = %q, want stub render_status", got[0].id)
	}
}

func TestRustMutatedFnsAndStub(t *testing.T) {
	base := []byte(`pub fn unchanged(x: i32) -> i32 { x }
fn altered(x: i32) -> i32 { x }
`)
	head := []byte(`pub fn unchanged(x: i32) -> i32 { x }
fn altered(x: i32) -> i32 { x + 1 }
fn added(x: i32) -> i32 { x * 2 }
#[cfg(test)]
mod tests {
	fn test_helper() -> i32 { 1 }
}
`)
	mutated := rustMutatedFns(base, head, nil)
	names := map[string]bool{}
	var added, altered rustItem
	for _, it := range mutated {
		names[it.name] = true
		switch it.name {
		case "added":
			added = it
		case "altered":
			altered = it
		}
	}
	if !names["added"] || !names["altered"] || names["unchanged"] || names["test_helper"] {
		t.Fatalf("rustMutatedFns names %v, want added and altered only", names)
	}
	for _, it := range []rustItem{added, altered} {
		stubbed := rustStubFunction(head, it)
		scan := rustScan(stubbed)
		var body string
		for _, got := range scan.items {
			if got.kind == "fn" && got.name == it.name {
				body = string(stubbed[got.bodyStart:got.bodyEnd])
			}
		}
		if !strings.Contains(body, "unimplemented!()") {
			t.Errorf("stub of %s lacks the divergence: %q", it.name, body)
		}
		if strings.Contains(body, "x * 2") || strings.Contains(body, "x + 1") {
			t.Errorf("stub of %s kept its body: %q", it.name, body)
		}
	}
}

func TestRustMutatedFnsIgnoresMovedFunction(t *testing.T) {
	base := []byte(`fn add(x: i32) -> i32 { x + 1 }
fn changed(x: i32) -> i32 { x }
`)
	head := []byte(`mod nested {
    // a move re-indents and may move a comment with it
    fn add(x: i32) -> i32 {
        x + 1
    }
}

fn changed(x: i32) -> i32 { x + 2 }
fn fresh(x: i32) -> i32 { x }
`)
	index := rustFunctionIndex{}
	rustIndexFunctions(index, base)
	mutated := rustMutatedFns(nil, head, index)
	names := map[string]bool{}
	for _, it := range mutated {
		names[it.name] = true
	}
	if names["add"] || !names["changed"] || !names["fresh"] {
		t.Fatalf("rustMutatedFns names %v, want changed and fresh only (add was moved)", names)
	}
}

// A move into a new module file is not a new function: the merge-base index
// knows its tokens exist, so no stub is offered and the run cannot credit the
// test with a RED that only the stub's panic produced.
func TestRustMovedFunctionIsNotStubbed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": `pub fn add(x: i32) -> i32 { x + 1 }

#[cfg(test)]
mod tests {
    use super::add;

    #[test]
    fn add_works() {
        assert_eq!(add(1), 2);
    }
}
`,
	}, map[string]string{
		"src/lib.rs": `pub mod math;

#[cfg(test)]
mod tests {
    use crate::math::add;

    #[test]
    fn add_works() {
        assert_eq!(add(2), 3);
    }
}
`,
		"src/math.rs": `pub fn add(x: i32) -> i32 { x + 1 }
`,
	})
	r := f.run()
	expect(t, r, "BUILD_ONLY", map[string]string{"tests::add_works": vBuildOnly})
}

// ---- end to end --------------------------------------------------------------------

// rustCrate reads the fixture crate from testdata: the head tree of the Rust
// fixtures below. The base tree (below) is a stub the guard test notices.
func rustCrate(t *testing.T) map[string]string {
	t.Helper()
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join("testdata", "rust_crate", p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return map[string]string{
		"Cargo.toml":        read("Cargo.toml"),
		"Cargo.lock":        read("Cargo.lock"),
		"src/lib.rs":        read("src/lib.rs"),
		"src/tests.rs":      read("src/tests.rs"),
		"tests/it_works.rs": read("tests/it_works.rs"),
	}
}

const rustBaseLib = `pub fn classify_word(word: &str) -> u32 {
	let _ = word;
	0
}

#[cfg(test)]
mod tests;
`

const rustBaseTests = `fn is_letter(c: char) -> bool {
	c.is_alphabetic()
}

fn first<'a>(s: &'a str) -> &'a str {
	s
}

#[test]
fn decorative_uses_raw() {
	let c = 'x';
	assert!(is_letter(c));
	assert_eq!(first("ab"), "a");
}
`

// An inline #[cfg(test)] module is the common Rust shape: the added test and
// the production change live in one file. The revert must put the production
// code back while keeping the head test code, or there is no test left to
// judge. Mutation: selecting the adapter only for files classified as tests
// ends this NO_TESTS before anything runs; a whole-file revert makes the new
// test absent on the revert instead of RED.
func TestRustInlineModuleGuardRed(t *testing.T) {
	requireCargo(t)
	baseLib := `pub fn classify_number(x: i32) -> i32 {
    x
}

#[cfg(test)]
mod tests {
    use super::classify_number;

    #[test]
    fn positive_stays() {
        assert_eq!(classify_number(2), 2);
    }
}
`
	headLib := `pub fn classify_number(x: i32) -> i32 {
    if x < 0 { -x } else { x }
}

#[cfg(test)]
mod tests {
    use super::classify_number;

    #[test]
    fn positive_stays() {
        assert_eq!(classify_number(2), 2);
    }

    fn negative_expected() -> i32 {
        2
    }

    #[test]
    fn negative_is_abs() {
        assert_eq!(std::env::var("OXRED_FIXTURE").unwrap(), "ready");
        assert_eq!(classify_number(-2), negative_expected());
    }
}
`
	f := newFixture(t, map[string]string{
		"Cargo.toml":         "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/lib.rs":         baseLib,
		".oxred/policy.toml": `test_wrapper = ["wrap.sh"]`,
		"wrap.sh": `#!/bin/sh
export OXRED_FIXTURE=ready
exec "$@"
`,
	}, map[string]string{
		"src/lib.rs": headLib,
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"tests::negative_is_abs": vRed})
}

// A function the change adds has no merge-base body to revert to. Reverting
// the file breaks the compile of its new test; the last rung must instead
// compile at head with that named function diverging, and the test must fail
// by a panic, not by a build error. Mutation: not recording fn body offsets
// in the lexer leaves only the file and hunk reverts, both build errors, and
// this ends BUILD_ONLY.
func TestRustAddedFunctionStubRed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub fn unchanged(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"src/lib.rs": `pub fn unchanged(x: i32) -> i32 {
    x
}

pub fn double(x: i32) -> i32 {
    x * 2
}

#[cfg(test)]
mod tests {
    use super::double;

    #[test]
    fn added_function_guards() {
        assert_eq!(double(2), 4);
    }
}
`,
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"tests::added_function_guards": vRed})
	for _, tr := range r.Tests {
		if tr.Name == "tests::added_function_guards" && !strings.Contains(tr.Reason, "stub double") {
			t.Errorf("RED reason %q, want the stub double mutant", tr.Reason)
		}
	}
}

// A workspace member below the repository root is its own unit, and its
// integration target is selected relative to the member root rather than the
// repository root. Mutation: dropping the root-relative conversion in
// rustListIDs makes cargo list the lib target for tests/it.rs, finds no
// it_guards id there and ends HEAD_FAILS.
func TestRustNestedCrateGuardRed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"crates/fx/Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"crates/fx/src/lib.rs": "pub fn classify_number(x: i32) -> i32 {\n    x\n}\n",
	}, map[string]string{
		"crates/fx/src/lib.rs":  "pub fn classify_number(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
		"crates/fx/tests/it.rs": "use fx::classify_number;\n\n#[test]\nfn it_guards() {\n    assert_eq!(classify_number(-2), 2);\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"it_guards": vRed})
	for _, tr := range r.Tests {
		if tr.Name == "it_guards" && tr.Unit != "crates/fx" {
			t.Errorf("nested crate unit %q, want crates/fx", tr.Unit)
		}
	}
}

// A test may live in a support module of an integration target
// (tests/it/util.rs, pulled in by tests/it/main.rs). It has no cargo target of its
// own, but libtest reports it inside the owning target as util::<name>.
// Mutation: returning no target for support modules in rustTargetCandidates
// leaves the parsed name unmapped and the run HEAD_FAILS.
func TestRustIntegrationSupportModuleGuardRed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml":       "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs":       "pub fn classify_number(x: i32) -> i32 {\n    x\n}\n",
		"tests/it/main.rs": "mod util;\n",
		"tests/it/util.rs": "",
	}, map[string]string{
		"src/lib.rs":       "pub fn classify_number(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
		"tests/it/util.rs": "use fx::classify_number;\n\n#[test]\nfn it_guards() {\n    assert_eq!(classify_number(-2), 2);\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"util::it_guards": vRed})
}

// The usual shared integration-test module is tests/common/mod.rs, imported
// by a target such as tests/it.rs. It belongs to no target-shaped directory,
// so listing must try the integration targets until the one whose libtest ids
// contain common::<name>. Mutation: returning after the first successful
// --list in rustListIDs lists empty aaa.rs and never reaches it.rs.
func TestRustIntegrationSharedModuleGuardRed(t *testing.T) {
	requireCargo(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml":          "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs":          "pub fn classify_number(x: i32) -> i32 {\n    x\n}\n",
		"tests/aaa.rs":        "",
		"tests/it.rs":         "mod common;\n",
		"tests/common/mod.rs": "",
	}, map[string]string{
		"src/lib.rs":          "pub fn classify_number(x: i32) -> i32 {\n    if x < 0 { -x } else { x }\n}\n",
		"tests/common/mod.rs": "use fx::classify_number;\n\n#[test]\nfn it_guards() {\n    assert_eq!(classify_number(-2), 2);\n}\n",
	})
	r := f.run()
	expect(t, r, "RED", map[string]string{"common::it_guards": vRed})
}

// The guard test in mod tests and the integration test in tests/ both pin
// classify_word: on the reverted stub they fail (RED). The decorative test
// touches none of the changed logic and passes on both trees (NOT_RED), so
// the run is PARTIAL. The ids come from `cargo test --list`: the lib target
// reports the file module's tests as tests::<name>, the tests/ target reports
// it_works bare.
func TestRustGuardRed(t *testing.T) {
	requireCargo(t)
	head := rustCrate(t)
	f := newFixture(t, map[string]string{
		"Cargo.toml":   head["Cargo.toml"],
		"Cargo.lock":   head["Cargo.lock"],
		"src/lib.rs":   rustBaseLib,
		"src/tests.rs": rustBaseTests,
	}, head)
	r := f.run()
	expect(t, r, "PARTIAL", map[string]string{
		"tests::guard_counts_letters": vRed,
		"it_works":                    vRed,
		"tests::decorative_uses_raw":  vNotRed,
	})
	narrow := false
	for _, cmd := range r.Commands {
		if !strings.Contains(cmd, " --exact ") {
			continue
		}
		if strings.Contains(cmd, " --tests ") {
			t.Errorf("filtered cargo run builds every test target: %s", cmd)
		}
		if strings.Contains(cmd, " --lib ") && strings.Contains(cmd, " --test it_works ") {
			narrow = true
		}
	}
	if !narrow {
		t.Errorf("no filtered cargo run selects exactly the lib and it_works targets: %v", r.Commands)
	}
}
