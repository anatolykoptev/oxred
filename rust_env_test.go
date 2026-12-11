// SPDX-License-Identifier: Apache-2.0

package main

// The Rust toolchain and cargo-home boundaries: the sandboxed build gets a
// private cargo home (no caller credentials), the fetch runs from a neutral
// dir with it, a shared target dir is never writable, and a cargo that does
// not run ends the run as an environment error. None of these need a
// toolchain: cargo is a script that records how it was started.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// requireCargo gates the end-to-end Rust fixture runs: a missing cargo is
// fatal in CI (as before) and a skip elsewhere; a cargo that is on PATH but
// cannot run (a rustup shim with no default toolchain, as under a nested
// runner with a replaced HOME) is a skip naming the reason, probed with the
// toolchain location the adapter itself passes.
func requireCargo(t *testing.T) {
	t.Helper()
	bin, err := exec.LookPath("cargo")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("cargo prerequisite missing in CI: no cargo on PATH")
		}
		t.Skip("cargo not on PATH: the Rust fixture runs need the toolchain")
	}
	env := cleanEnv()
	if ru := rustupHomeFor(bin); ru != "" {
		env = cleanEnv("RUSTUP_HOME=" + ru)
	}
	cmd := exec.Command(bin, "--version")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cargo is on PATH but does not run (%v: %s): the Rust fixture runs need a usable toolchain", err, strings.TrimSpace(string(out)))
	}
}

// fakeCargo writes a cargo stand-in that records its cwd, CARGO_HOME and
// arguments to log, then exits with code (printing msg on stderr).
func fakeCargo(t *testing.T, log string, code int, msg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cargo")
	script := "#!/bin/sh\nprintf '%s|%s|%s\\n' \"$PWD\" \"$CARGO_HOME\" \"$*\" >> '" + log + "'\n" +
		"echo '" + msg + "' >&2\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The run's cargo home is private: inside the run dir, whatever the caller's
// CARGO_HOME holds (a registry token file) stays unreadable by the sandboxed
// build, and a caller's absolute CARGO_TARGET_DIR is never made writable.
// Mutation: restoring the caller's cargo home in newIsolation (rustCargoHome)
// and the extraWrites grant for CARGO_TARGET_DIR makes the env, reads and
// profile assertions here fail.
func TestRustCargoHomeIsPrivate(t *testing.T) {
	callerHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(callerHome, "credentials.toml"), []byte("[registry]\ntoken = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shared := t.TempDir()
	t.Setenv("CARGO_HOME", callerHome)
	t.Setenv("CARGO_TARGET_DIR", shared)
	run := t.TempDir()
	rc := &runCtx{repo: t.TempDir(), wt: t.TempDir(), opt: &options{}}
	iso, err := newIsolation(context.Background(), rc, run, true)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range iso.env {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	if got := env["CARGO_HOME"]; got != filepath.Join(run, "cargo-home") || got == callerHome {
		t.Errorf("CARGO_HOME %q, want the private %q", got, filepath.Join(run, "cargo-home"))
	}
	if got := env["CARGO_TARGET_DIR"]; !strings.HasPrefix(got, run+string(filepath.Separator)) {
		t.Errorf("CARGO_TARGET_DIR %q, want one inside the run dir %q", got, run)
	}
	for _, r := range iso.rustReads() {
		if strings.HasPrefix(r, callerHome) || strings.HasPrefix(r, shared) {
			t.Errorf("sandbox reads %q: the caller's cargo home or target dir", r)
		}
	}
	if err := os.MkdirAll(filepath.Join(run, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := iso.writeProfile(iso.rustReads(), nil); err != nil {
		t.Fatal(err)
	}
	prof := []byte(iso.profileBase)
	for _, bad := range []string{callerHome, shared} {
		if strings.Contains(string(prof), canonPath(bad)) || strings.Contains(string(prof), bad) {
			t.Errorf("sandbox profile names %q", bad)
		}
	}
}

// RUSTUP_HOME is found from the cargo shim's own location when HOME no longer
// points at the user's home. Mutation: dropping the sibling derivation in
// rustupHomeFor leaves "" under a replaced HOME and fails here.
func TestRustupHomeFollowsCargoBinary(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{filepath.Join(root, ".cargo", "bin"), filepath.Join(root, ".rustup")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("RUSTUP_HOME", "")
	t.Setenv("HOME", t.TempDir()) // a nested runner's scratch home
	if got, want := rustupHomeFor(filepath.Join(root, ".cargo", "bin", "cargo")), filepath.Join(root, ".rustup"); got != want {
		t.Errorf("rustupHomeFor = %q, want %q", got, want)
	}
	t.Setenv("RUSTUP_HOME", "/explicit/rustup")
	if got := rustupHomeFor(filepath.Join(root, ".cargo", "bin", "cargo")); got != "/explicit/rustup" {
		t.Errorf("an explicit RUSTUP_HOME must win, got %q", got)
	}
}

// The dependency fetch runs from the run dir with the private cargo home, not
// from inside the crate it fetches for (a crate's .cargo/config.toml and
// rust-toolchain file steer cargo by cwd). Mutation: running it in
// filepath.Dir(manifest) again makes the cwd assertion fail.
func TestRustFetchRunsOutsideTheCrate(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, "crate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "crate", "Cargo.toml"), []byte("[package]\nname = \"fx\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	iso := &isolation{run: run, cargoHome: filepath.Join(run, "cargo-home"), bins: map[string]string{"cargo": fakeCargo(t, log, 0, "")}}
	iso.fetchEnv = cleanEnv(iso.rustEnv()...)
	cargoFetch(context.Background(), iso, wt)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal("cargo fetch never ran: ", err)
	}
	cwd, home, args := splitLog(string(b))
	if canonPath(cwd) != canonPath(run) {
		t.Errorf("fetch ran in %q, want the run dir %q", cwd, run)
	}
	if home != iso.cargoHome {
		t.Errorf("fetch CARGO_HOME %q, want the private %q", home, iso.cargoHome)
	}
	if !strings.HasPrefix(args, "fetch --manifest-path") {
		t.Errorf("fetch args %q", args)
	}
}

func splitLog(s string) (cwd, home, args string) {
	parts := strings.SplitN(strings.TrimSpace(s), "|", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

// A cargo that does not run is the caller's environment: the run ends as an
// environment error (class env_setup), not a verdict on the tests. Mutation:
// dropping the rustToolchainCheck call in run (or returning nil from it) lets
// the broken toolchain through to the test runs; the assertion on the error
// type fails.
func TestRustToolchainUnusableIsEnvError(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	iso := &isolation{run: t.TempDir(), bins: map[string]string{"cargo": fakeCargo(t, log, 1, "rustup could not choose a version of cargo to run")}}
	iso.fetchEnv = cleanEnv()
	err := rustToolchainCheck(context.Background(), iso)
	var ee *envError
	if !errors.As(err, &ee) {
		t.Fatalf("rustToolchainCheck = %v, want an *envError", err)
	}
	if !strings.Contains(ee.msg, "rustup could not choose") {
		t.Errorf("message %q lacks the toolchain's own diagnosis", ee.msg)
	}
	if class, _ := classifyError(context.Background(), err); class != classEnvSetup {
		t.Errorf("class %q, want %q", class, classEnvSetup)
	}
	iso.bins["cargo"] = fakeCargo(t, log, 0, "")
	if err := rustToolchainCheck(context.Background(), iso); err != nil {
		t.Errorf("a working cargo must pass, got %v", err)
	}
}

// End to end: with a cargo that does not run on PATH, a Rust change ends ERROR
// with class env_setup, never a verdict on the test. Mutation: removing the
// rustToolchainCheck call in core.go lets the run proceed to the tests, and
// the class assertion fails.
func TestRustBrokenCargoRunIsEnvSetup(t *testing.T) {
	bindir := filepath.Dir(fakeCargo(t, filepath.Join(t.TempDir(), "log"), 1, "rustup could not choose a version of cargo to run"))
	t.Setenv("PATH", bindir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := newFixture(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub fn one() -> i32 {\n    1\n}\n",
	}, map[string]string{
		"src/lib.rs": "pub fn one() -> i32 {\n    1\n}\n\n#[cfg(test)]\nmod tests {\n    use super::one;\n\n    #[test]\n    fn one_is_one() {\n        assert_eq!(one(), 1);\n    }\n}\n",
	})
	r := f.run()
	if r.Verdict != "ERROR" || r.ReasonClass != classEnvSetup {
		t.Errorf("verdict %s class %q (%s), want ERROR %s", r.Verdict, r.ReasonClass, r.Reason, classEnvSetup)
	}
}
