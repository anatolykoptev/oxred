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
// runner with a replaced HOME) fails CI and skips locally, probed with the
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
		if os.Getenv("CI") != "" {
			t.Fatalf("cargo is on PATH but does not run in CI (%v: %s): the Rust fixture runs need a usable toolchain", err, strings.TrimSpace(string(out)))
		}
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
	if !strings.Contains(string(prof), "(deny file-read* (subpath "+strconv.Quote(canonPath(callerHome))+")") &&
		!strings.Contains(string(prof), "(deny file-read* (subpath "+strconv.Quote(callerHome)+")") {
		t.Errorf("sandbox profile lacks the caller cargo home deny for %q:\n%s", callerHome, prof)
	}
	if strings.Contains(string(prof), canonPath(shared)) || strings.Contains(string(prof), shared) {
		t.Errorf("sandbox profile names the shared target dir %q", shared)
	}
}

// A caller cargo home outside the user-data roots is denied by path, not left
// readable by (allow default). The test uses a path string only: no host dir.
// Mutation: dropping callerCargoHome from writeProfile lets /opt/... stay
// readable; the deny assertion fails.
func TestRustCallerCargoHomeDeniedOutsideUserDataRoots(t *testing.T) {
	callerHome := filepath.Join(string(filepath.Separator), "opt", "oxred-test-cargo-home")
	run := t.TempDir()
	if err := os.MkdirAll(filepath.Join(run, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	alias := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "cargo"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	tc := newRustToolchain("", filepath.Join(alias, "cargo"), "", "")
	for _, grant := range tc.dirs {
		if grant == home || grant == filepath.Dir(home) {
			t.Fatalf("standalone cargo grants its ancestor %s", grant)
		}
	}
	iso := &isolation{
		run:             run,
		callerCargoHome: callerHome,
		rustupHome:      filepath.Join(string(filepath.Separator), "rustup"),
		rustTools: map[string]rustToolchain{
			"/src/direct": tc,
			"/src/crate":  {name: "nightly", dirs: []string{"/rustup/toolchains/nightly"}},
		},
	}
	rc := &runCtx{wt: t.TempDir(), repo: t.TempDir(), opt: &options{}}
	reads := iso.toolchainReads(context.Background(), rc, nil)
	if err := iso.writeProfile(reads, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(iso.profileBase, "(subpath "+strconv.Quote(canonPath(home))+")") {
		t.Fatal("recursive grant on intermediate symlink")
	}
	if strings.LastIndex(iso.profileBase, "(deny file-read*") < strings.LastIndex(iso.profileBase, "(allow file-read*") {
		t.Fatal("later grants can reopen the caller cargo home")
	}
	prof := string(iso.profileBase)
	if !strings.Contains(prof, "(deny file-read* (subpath "+strconv.Quote(callerHome)+"))") {
		t.Errorf("sandbox profile lacks the explicit cargo-home deny:\n%s", prof)
	}
	if strings.Contains(prof, "(allow file-read* (subpath "+strconv.Quote(iso.rustupHome)+"))") {
		t.Errorf("sandbox allows all of RUSTUP_HOME instead of the resolved toolchain:\n%s", prof)
	}
	if !strings.Contains(prof, "(subpath "+strconv.Quote("/rustup/toolchains/nightly")+")") {
		t.Errorf("sandbox lacks the resolved toolchain dir:\n%s", prof)
	}
}

// A rust-toolchain.toml channel is resolved even when rustup has no default:
// the file, not the working directory or rustup's default, chooses the run's
// toolchain. Mutation: asking rustup for its active toolchain first (or letting
// rustup read the crate dir) fails here before `cargo test` is reached.
func TestRustToolchainFileWinsOverMissingDefault(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "rustup.log")
	cargo := fakeCargo(t, filepath.Join(dir, "cargo.log"), 0, "")
	binDir := filepath.Dir(cargo)
	for _, name := range []string{"rustc", "rustdoc"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rustup := filepath.Join(binDir, "rustup")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"case \"$1\" in\n" +
		"  show) echo 'no default toolchain' >&2; exit 1 ;;\n" +
		"  which) echo \"" + binDir + "/$4\" ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(rustup, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rustup"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	wt := t.TempDir()
	for p, src := range map[string]string{
		"Cargo.toml":          "[package]\nname = \"fx\"\nversion = \"0.1.0\"\n",
		"src/lib.rs":          "pub fn one() -> i32 { 1 }\n",
		"rust-toolchain.toml": "[toolchain]\nchannel = \"nightly-2026-01-01\"\n",
	} {
		full := filepath.Join(wt, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := t.TempDir()
	iso := &isolation{run: run, cargoHome: filepath.Join(run, "cargo-home"), rustupHome: t.TempDir(),
		bins: map[string]string{"cargo": cargo}, rustTools: map[string]rustToolchain{}}
	rc := &runCtx{wt: wt, rust: true, changes: []change{{Path: "src/lib.rs", Status: 'M'}}}
	if err := iso.resolveRustToolchains(context.Background(), rc); err != nil {
		t.Fatalf("resolveRustToolchains = %v, want the file's toolchain", err)
	}
	tc, ok := iso.rustToolchainForDir(wt)
	if !ok || tc.name != "nightly-2026-01-01" {
		t.Fatalf("resolved toolchain = %+v, want nightly-2026-01-01", tc)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal("rustup never ran: ", err)
	}
	if strings.Contains(string(b), "show active-toolchain") {
		t.Errorf("resolution asked rustup for a default although the crate names a channel:\n%s", b)
	}
}

// The channel is read from the repository's toolchain file, not from rustup's
// working-directory lookup, and the toolchain name drives `rustup which`.
// Mutation: letting rustup choose the toolchain from the crate dir (or
// skipping the file) names the default and fails the log assertion.
func TestRustToolchainFileDrivesRustup(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "rustup.log")
	cargoLog := filepath.Join(dir, "cargo.log")
	cargo := fakeCargo(t, cargoLog, 0, "")
	binDir := filepath.Dir(cargo)
	for _, name := range []string{"rustc", "rustdoc"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rustup := filepath.Join(dir, "rustup")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"case \"$1\" in\n" +
		"  which) echo \"" + binDir + "/$4\" ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(rustup, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	iso := &isolation{run: run, cargoHome: filepath.Join(run, "cargo-home"), rustupHome: t.TempDir(),
		bins: map[string]string{"cargo": cargo}, rustTools: map[string]rustToolchain{}}
	got, err := iso.resolveRustToolchain(context.Background(), &runCtx{}, "nightly-2026-01-01", rustup, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.name != "nightly-2026-01-01" || got.cargo != canonPath(cargo) {
		t.Errorf("toolchain = %+v, want the file's name and %q", got, canonPath(cargo))
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal("rustup never ran: ", err)
	}
	for _, tool := range []string{"cargo", "rustc", "rustdoc"} {
		if !strings.Contains(string(b), "which --toolchain nightly-2026-01-01 "+tool) {
			t.Errorf("rustup log lacks the pinned %s lookup:\n%s", tool, b)
		}
	}
}

func TestParseRustToolchainFile(t *testing.T) {
	for _, c := range []struct {
		name, path, src string
		want            string
		bad             bool
	}{
		{"toml channel", "rust-toolchain.toml", "[toolchain]\nchannel = \"nightly-2026-01-01\"\n", "nightly-2026-01-01", false},
		{"legacy line", "rust-toolchain", "# pinned\nstable\n", "stable", false},
		{"path", "rust-toolchain.toml", "[toolchain]\npath = \"/repo/toolchain\"\n", "", true},
		{"broken toml", "rust-toolchain.toml", "[toolchain\nchannel = \"stable\"\n", "", true},
	} {
		got, err := parseRustToolchain(c.path, []byte(c.src))
		if c.bad {
			var ee *envError
			if !errors.As(err, &ee) {
				t.Errorf("%s: err = %v, want an *envError", c.name, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v, want %q", c.name, got, err, c.want)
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
	iso := &isolation{run: run, cargoHome: filepath.Join(run, "cargo-home"), rustTools: map[string]rustToolchain{filepath.Join(wt, "crate"): {cargo: fakeCargo(t, log, 0, "")}}}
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

// A cargo that does not run is the caller's environment: resolution ends as an
// environment error (class env_setup), not a verdict on the tests. Mutation:
// dropping the cargo --version probe in checkRustCargo lets the broken
// toolchain through to the test runs; the error-type assertion fails.
func TestRustToolchainUnusableIsEnvError(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	iso := &isolation{run: t.TempDir(), bins: map[string]string{"cargo": fakeCargo(t, log, 1, "rustup could not choose a version of cargo to run")}}
	_, err := iso.directRustToolchain(context.Background())
	var ee *envError
	if !errors.As(err, &ee) {
		t.Fatalf("directRustToolchain = %v, want an *envError", err)
	}
	if !strings.Contains(ee.msg, "rustup could not choose") {
		t.Errorf("message %q lacks the toolchain's own diagnosis", ee.msg)
	}
	if class, _ := classifyError(context.Background(), err); class != classEnvSetup {
		t.Errorf("class %q, want %q", class, classEnvSetup)
	}
	iso.bins["cargo"] = fakeCargo(t, log, 0, "")
	if _, err := iso.directRustToolchain(context.Background()); err != nil {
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
