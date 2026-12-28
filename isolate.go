// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Isolation of the code under check. Test code is untrusted (a coder agent
// wrote it), so it runs:
//   - in a standalone clone (`git clone --shared`) inside a private run dir,
//     never in a worktree of the caller's repo: a worktree's .git file points
//     back at the real repo, whatever GIT_CEILING_DIRECTORIES says, and a
//     global GIT_DIR would break tests that create their own repos. The clone
//     reads the real object store through alternates and writes only its own
//     .git; its origin remote is removed;
//   - with HOME, TMPDIR and tool caches inside the run dir, the toolchain
//     resolved to real binaries first (version-manager shims read ~/.config),
//     and no credentials in the environment;
//   - with --link sources copied (APFS clone where possible), never symlinked,
//     so a test cannot write into the caller's node_modules or .venv;
//   - on macOS under sandbox-exec (sandbox.go): writes only to the run dir;
//     reads under user-data roots denied except the toolchains; no network,
//     no host listener on loopback, no Keychain or LaunchServices.

const (
	runPrefix = "oxred-run-"
	runMarker = ".oxred-run"
)

type isolation struct {
	run, home, tmp, cache string
	env                   []string
	bins                  map[string]string        // logical name -> real binary
	cargoHome             string                   // the run's private CARGO_HOME: no caller config, credentials or cache
	rustupHome            string                   // the toolchain location, passed explicitly (RUSTUP_HOME)
	callerCargoHome       string                   // the caller's real cargo home, denied to the sandbox
	rustTools             map[string]rustToolchain // absolute crate root -> resolved toolchain
	profile               string                   // sandbox profile path; "" = no sandbox
	params                []string                 // sandbox-exec -D NAME=VALUE
	status                string                   // "on" or "off: reason"
	notes                 []string                 // setup notes for the report
	fetchEnv              []string                 // env for go mod download
	profileBase           string                   // profile without the per-command loopback rules
	loopback              []int                    // --loopback-port
	reads                 []string                 // roots the profile lets test runs read
	seq                   int
	mu                    sync.Mutex
}

// newRunDir makes the private run dir: out/, home/, tmp/, cache/ and the
// clone at wt/. It carries a marker so removeRunDir deletes only our dirs.
func newRunDir() (string, error) {
	d, err := os.MkdirTemp("", runPrefix)
	if err != nil {
		return "", err
	}
	if d, err = filepath.EvalSymlinks(d); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(d, runMarker), nil, 0o600); err != nil {
		return "", err
	}
	for _, s := range []string{"out", "home", "tmp", "cache"} {
		if err := os.Mkdir(filepath.Join(d, s), 0o700); err != nil {
			return "", err
		}
	}
	return d, nil
}

// removeRunDir deletes a dir made by newRunDir and refuses anything else: a
// symlink, a dir outside the temp dir, a name without our prefix, or one
// without our marker.
func removeRunDir(d string) error {
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
		return fmt.Errorf("refusing to remove %s: not a plain dir", d)
	case filepath.Dir(d) != tmp || !strings.HasPrefix(filepath.Base(d), runPrefix):
		return fmt.Errorf("refusing to remove %s: not an oxred run dir", d)
	case !fileExists(filepath.Join(d, runMarker)):
		return fmt.Errorf("refusing to remove %s: no %s marker", d, runMarker)
	}
	// the marker goes last: a removal cut short (oxred killed during
	// cleanup) leaves a dir that is still recognisably ours
	ents, err := os.ReadDir(d)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != runMarker {
			if err := os.RemoveAll(filepath.Join(d, e.Name())); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(d)
}

// copyLink copies src to dst for --link: an APFS clone on macOS (cheap),
// reflink where the filesystem has it, a plain copy otherwise. Symlinks inside
// are copied as links (pnpm's relative store links keep working).
func copyLink(ctx context.Context, src, dst string) error {
	var tries [][]string
	cp := "cp"
	if runtime.GOOS == "darwin" {
		// Homebrew coreutils may precede /bin on PATH. Only the system cp
		// understands -c, so use it for the APFS clone and its fallback.
		cp = "/bin/cp"
		tries = append(tries, []string{"-c", "-R", src, dst})
	} else {
		tries = append(tries, []string{"-R", "--reflink=auto", src, dst})
	}
	tries = append(tries, []string{"-R", src, dst})
	var last error
	for _, a := range tries {
		_ = os.RemoveAll(dst) // dst is inside our clone; a failed try may leave a partial copy
		out, err := exec.CommandContext(ctx, cp, a...).CombinedOutput()
		if err == nil {
			return nil
		}
		last = fmt.Errorf("cp %s: %v: %s", strings.Join(a, " "), err, strings.TrimSpace(string(out)))
	}
	return last
}

// rehomeVenv rewrites .pth files and editable-install finders in a copied
// virtualenv so they point at the clone, not at the caller's checkout: an
// editable install would otherwise import the unreverted source and make
// every revert invisible.
func rehomeVenv(venv, repo, wt string) (int, error) {
	olds := []string{repo}
	if r, err := filepath.EvalSymlinks(repo); err == nil && r != repo {
		olds = append(olds, r)
	}
	n := 0
	err := filepath.WalkDir(venv, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b := filepath.Base(p)
		if !strings.HasSuffix(b, ".pth") && !(strings.HasPrefix(b, "__editable__") && strings.HasSuffix(b, ".py")) {
			return nil
		}
		c, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		s := string(c)
		for _, o := range olds {
			s = strings.ReplaceAll(s, o, wt)
		}
		if s != string(c) {
			n++
			return os.WriteFile(p, []byte(s), 0o644)
		}
		return nil
	})
	return n, err
}

// goEnvKeys are carried into the test env explicitly (GOENV=off there).
var goEnvKeys = []string{"GOROOT", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "GOPRIVATE", "GONOPROXY",
	"GONOSUMDB", "GOINSECURE", "GOEXPERIMENT", "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS",
	"CGO_FFLAGS", "CGO_LDFLAGS", "GOAMD64", "GOARM64", "GOTOOLCHAIN"}

// newIsolation resolves the toolchain in the caller's environment, then
// builds the test environment and the sandbox profile.
func newIsolation(ctx context.Context, rc *runCtx, run string, noSandbox bool) (*isolation, error) {
	iso := &isolation{run: run, home: filepath.Join(run, "home"), tmp: filepath.Join(run, "tmp"),
		cache: filepath.Join(run, "cache"), bins: map[string]string{}}
	goenv := map[string]string{}
	if out, err := exec.CommandContext(ctx, "go", append([]string{"env", "-json", "GOPROXY", "GOSUMDB"}, goEnvKeys...)...).Output(); err == nil {
		_ = json.Unmarshal(out, &goenv)
		if g := filepath.Join(goenv["GOROOT"], "bin", "go"); goenv["GOROOT"] != "" && fileExists(g) {
			iso.bins["go"] = g
		}
	}
	if out, err := exec.CommandContext(ctx, "node", "-p", "process.execPath").Output(); err == nil {
		iso.bins["node"] = strings.TrimSpace(string(out))
	}
	if b, err := exec.LookPath("cargo"); err == nil {
		iso.bins["cargo"] = b
	}
	py := rc.python()
	if !filepath.IsAbs(py) {
		if out, err := exec.CommandContext(ctx, py, "-c", "import sys; print(sys.executable)").Output(); err == nil {
			iso.bins[py] = strings.TrimSpace(string(out))
		}
	}
	extra := []string{
		"HOME=" + iso.home, "TMPDIR=" + iso.tmp + "/", "XDG_CACHE_HOME=" + iso.cache,
		"XDG_CONFIG_HOME=" + filepath.Join(iso.home, ".config"), "XDG_DATA_HOME=" + filepath.Join(iso.home, ".local", "share"),
		"npm_config_cache=" + filepath.Join(iso.cache, "npm"), "UV_CACHE_DIR=" + filepath.Join(iso.cache, "uv"),
		"PIP_CACHE_DIR=" + filepath.Join(iso.cache, "pip"), "PYTHONDONTWRITEBYTECODE=1", "NO_COLOR=1", "FORCE_COLOR=0",
		// modules are downloaded before the sandbox starts; inside it nothing is fetched
		"GOENV=off", "GOPROXY=off", "GOSUMDB=off", "GOWORK=" + os.Getenv("GOWORK"),
	}
	for _, k := range goEnvKeys {
		if v := goenv[k]; v != "" && k != "GOCACHE" {
			extra = append(extra, k+"="+v)
		}
	}
	gc, note := goCacheEnv(goenv["GOCACHE"], iso.cache)
	extra = append(extra, gc...)
	iso.notes = append(iso.notes, note...)
	// The Rust toolchain: cargo runs with a private CARGO_HOME inside the run
	// dir (no caller config, credentials or registry cache; cargoFetch fills
	// its registry), and the toolchain location (RUSTUP_HOME) passed
	// explicitly, because the private HOME hides rustup's default. The target
	// dir is a build cache like GOCACHE: inside the run dir, never the
	// caller's (a shared CARGO_TARGET_DIR would be writable by the untrusted
	// build and reused by later ones) and never in the worktree, where the
	// tree-clean check would see every artifact.
	iso.cargoHome = filepath.Join(run, "cargo-home")
	iso.callerCargoHome = callerCargoHome()
	iso.rustupHome = rustupHomeFor(iso.bins["cargo"])
	iso.rustTools = map[string]rustToolchain{}
	if err := iso.resolveRustToolchains(ctx, rc); err != nil {
		return nil, err
	}
	delete(iso.bins, "cargo")
	extra = append(extra, iso.rustEnv()...)
	extra = append(extra, "CARGO_TARGET_DIR="+filepath.Join(iso.cache, "cargo-target"))
	var binDirs []string
	for _, b := range iso.bins {
		binDirs = append(binDirs, filepath.Dir(b))
	}
	extra = append(extra, "PATH="+strings.Join(append(binDirs, os.Getenv("PATH")), string(os.PathListSeparator)))
	extra = append(extra, cToolchainEnv(ctx, iso.cache)...)
	iso.env = testEnv(extra...)
	// go mod download: the test env (no credentials, private HOME) with the
	// caller's module proxy and checksum db; it reads a go.mod the change
	// controls, so it gets nothing more
	var fetch []string
	for _, e := range extra {
		if k, _, _ := strings.Cut(e, "="); k != "GOPROXY" && k != "GOSUMDB" && k != "GOCACHEPROG" {
			fetch = append(fetch, e)
		}
	}
	for _, k := range []string{"GOPROXY", "GOSUMDB"} {
		if v := goenv[k]; v != "" {
			fetch = append(fetch, k+"="+v)
		}
	}
	iso.fetchEnv = testEnv(fetch...)
	switch {
	case noSandbox:
		iso.status = "off: --no-sandbox"
	case runtime.GOOS != "darwin":
		iso.status = "off: no sandbox on " + runtime.GOOS + " (sandbox-exec is macOS only)"
	default:
		if err := exec.CommandContext(ctx, "sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
			iso.status = "off: sandbox-exec does not run here (" + err.Error() + "); is oxred itself sandboxed?"
			break
		}
		reads := append(iso.toolchainReads(ctx, rc, goenv), iso.run)
		if err := iso.writeProfile(reads, rc.opt.loopbackPorts); err != nil {
			return nil, err
		}
		iso.status = "on"
	}
	return iso, nil
}

// rustupHomeFor is where the rustup toolchains live: RUSTUP_HOME when the
// caller set it, else the sibling of the cargo home the cargo shim sits in
// (<home>/.cargo/bin/cargo -> <home>/.rustup), else ~/.rustup. A caller whose
// HOME was replaced (a nested runner) still finds its toolchain by the cargo
// binary it resolved. "" when none exists, leaving rustup to its default.
func rustupHomeFor(cargoBin string) string {
	if v := os.Getenv("RUSTUP_HOME"); v != "" {
		return v
	}
	var cands []string
	if cargoBin != "" {
		if ch := filepath.Dir(filepath.Dir(cargoBin)); filepath.Base(filepath.Dir(cargoBin)) == "bin" {
			cands = append(cands, filepath.Join(filepath.Dir(ch), ".rustup"))
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(h, ".rustup"))
	}
	for _, c := range cands {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

// rustEnv: the env a cargo run needs: the private cargo home and the
// explicit toolchain location.
func (iso *isolation) rustEnv() []string {
	out := []string{"CARGO_HOME=" + iso.cargoHome}
	if iso.rustupHome != "" {
		out = append(out, "RUSTUP_HOME="+iso.rustupHome)
	}
	return out
}

// rustToolchainForDir returns the record resolved for a crate root.
func (iso *isolation) rustToolchainForDir(dir string) (rustToolchain, bool) {
	if len(iso.rustTools) == 0 {
		return rustToolchain{}, false
	}
	t, ok := iso.rustTools[filepath.Clean(dir)]
	if !ok {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			t, ok = iso.rustTools[filepath.Clean(r)]
		}
	}
	return t, ok
}

// envOverlay replaces keys in base with extra.
func envOverlay(base []string, extra ...string) []string {
	if len(extra) == 0 {
		return base
	}
	keys := map[string]bool{}
	for _, e := range extra {
		keys[strings.SplitN(e, "=", 2)[0]] = true
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, e := range base {
		if !keys[strings.SplitN(e, "=", 2)[0]] {
			out = append(out, e)
		}
	}
	return append(out, extra...)
}

// envDrop removes keys from base.
func envDrop(base []string, keys ...string) []string {
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	out := make([]string, 0, len(base))
	for _, e := range base {
		if !drop[strings.SplitN(e, "=", 2)[0]] {
			out = append(out, e)
		}
	}
	return out
}

func (t rustToolchain) withEnv(base []string) []string {
	extra := t.env()
	for _, entry := range base {
		if path, ok := strings.CutPrefix(entry, "PATH="); ok && t.binDir != "" {
			extra = append(extra, "PATH="+t.binDir+string(os.PathListSeparator)+path)
			break
		}
	}
	return envOverlay(base, extra...)
}

// execEnv is the test env with the toolchain of the crate in dir pinned:
// absolute cargo/rustc/rustdoc and the explicit toolchain name.
func (iso *isolation) execEnv(dir string) []string {
	if t, ok := iso.rustToolchainForDir(dir); ok {
		return t.withEnv(iso.env)
	}
	return iso.env
}

// fetchEnvFor is the fetch env with the toolchain of the crate in dir pinned.
func (iso *isolation) fetchEnvFor(dir string) []string {
	if t, ok := iso.rustToolchainForDir(dir); ok {
		return t.withEnv(iso.fetchEnv)
	}
	return iso.fetchEnv
}

// cToolchainEnv resolves the C toolchain once, outside the sandbox, for cgo.
// /usr/bin/clang is an xcrun shim: inside the sandbox it can neither read
// nor write xcrun's lookup cache or clang's module cache in the per-user
// /var/folders dir, so every cgo compile re-resolved the SDK and rebuilt the
// system modules (in a cgo-heavy Go repo: 47 s per build, 4.7 s with
// these set). Values the caller set are kept; the module cache goes to the
// run dir either way.
func cToolchainEnv(ctx context.Context, cache string) []string {
	env := []string{"CLANG_MODULE_CACHE_PATH=" + filepath.Join(cache, "clang")}
	if runtime.GOOS != "darwin" {
		return env
	}
	resolve := func(key string, args ...string) {
		if os.Getenv(key) != "" {
			return
		}
		if out, err := exec.CommandContext(ctx, "xcrun", args...).Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				env = append(env, key+"="+v)
			}
		}
	}
	resolve("CC", "-f", "clang")
	resolve("CXX", "-f", "clang++")
	resolve("SDKROOT", "--show-sdk-path")
	return env
}

// goCacheEnv points test runs at a private GOCACHE, served read-through from
// the caller's cache by this binary's GOCACHEPROG (gocacheprog.go), so test
// code never writes the caller's cache.
func goCacheEnv(real, cache string) ([]string, []string) {
	env := []string{"GOCACHE=" + filepath.Join(cache, "go-build")}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	overlay := filepath.Join(cache, "go-overlay")
	switch {
	case real == "":
		return env, []string{"GOCACHEPROG off (no GOCACHE from go env): Go builds start from an empty private cache"}
	case err != nil:
		return env, []string{"GOCACHEPROG off (" + err.Error() + "): Go builds start from an empty private cache"}
	case strings.ContainsAny(exe+real+overlay, " \t\n"):
		return env, []string{"GOCACHEPROG off (a path holds a space): Go builds start from an empty private cache"}
	}
	if os.Getenv("GOCACHEPROG") != "" {
		return append(env, "GOCACHEPROG="+exe+" "+goCacheProgCmd+" "+real+" "+overlay),
			[]string{"your GOCACHEPROG is replaced by oxred's read-only overlay of GOCACHE " + real}
	}
	return append(env, "GOCACHEPROG="+exe+" "+goCacheProgCmd+" "+real+" "+overlay), nil
}

// exec runs a command of the code under check: resolved binary, test env,
// sandbox when on, process-group kill on timeout.
func (rc *runCtx) exec(ctx context.Context, dir, name string, args ...string) (procResult, error) {
	return rc.execCommand(ctx, dir, nil, false, name, args...)
}

// execTest keeps parsers and toolchain probes outside the wrapper. A runner
// with report set writes its machine report to the inherited fd 3.
func (rc *runCtx) execTest(ctx context.Context, dir string, report bool, name string, args ...string) (procResult, error) {
	return rc.execCommand(ctx, dir, rc.testWrapper, report, name, args...)
}

func (rc *runCtx) execCommand(ctx context.Context, dir string, prefix []string, report bool, name string, args ...string) (procResult, error) {
	bin := name
	if b := rc.iso.bins[name]; b != "" {
		bin = b
	}
	if name == "cargo" {
		t, ok := rc.iso.rustToolchainForDir(dir)
		if !ok {
			return procResult{}, &envError{msg: "unresolved Rust toolchain for " + dir, brief: "unresolved Rust toolchain"}
		}
		bin = t.cargo
	}
	env := rc.iso.execEnv(dir)
	if len(prefix) > 0 {
		argv := append([]string{}, prefix[1:]...)
		argv = append(argv, bin)
		bin, args = prefix[0], append(argv, args...)
	}
	// A mutant run of the line mutant pass carries its own timeout (see
	// runCtx.mutTimeout): the process-group kill waits runGrace behind it so
	// go's own -timeout ends the run first, within --timeout (procTimeout).
	timeout := rc.procTimeout()
	if rc.iso.profile != "" {
		rc.iso.mu.Lock()
		prof, err := rc.iso.profileNow()
		rc.iso.mu.Unlock()
		if err != nil {
			return procResult{}, err
		}
		full := append(append([]string{"-f", prof}, rc.iso.params...), bin)
		return runProcReport(ctx, dir, env, timeout, report, "sandbox-exec", append(full, args...)...)
	}
	return runProcReport(ctx, dir, env, timeout, report, bin, args...)
}

// goModDownload fetches every module the clone's go.mod files need, outside
// the sandbox and before any test code runs (it executes no repo code), so
// the sandboxed runs can keep the network closed.
func goModDownload(ctx context.Context, iso *isolation, wt string, extra map[string][]byte) []string {
	goBin := "go"
	if b := iso.bins["go"]; b != "" {
		goBin = b
	}
	var notes []string
	_ = filepath.WalkDir(wt, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "vendor" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.Name() != "go.mod" {
			return nil
		}
		dir := filepath.Dir(p)
		pr, err := runProc(ctx, dir, iso.fetchEnv, 10*time.Minute, goBin, "mod", "download")
		if err != nil || pr.Exit != 0 {
			notes = append(notes, fmt.Sprintf("go mod download in %s: %v %s", strings.TrimPrefix(dir, wt), err, tail(string(pr.Stderr), 3)))
		}
		return nil
	})
	// the merge-base module graph too: a dependency bump must still build at base
	for p, src := range extra {
		dir, err := os.MkdirTemp("", "oxred-basemod-")
		if err != nil {
			continue
		}
		_ = os.WriteFile(filepath.Join(dir, "go.mod"), src, 0o644)
		if sum, ok := extra[strings.TrimSuffix(p, "go.mod")+"go.sum"]; ok {
			_ = os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644)
		}
		if strings.HasSuffix(p, "go.mod") {
			pr, err := runProc(ctx, dir, iso.fetchEnv, 10*time.Minute, goBin, "mod", "download")
			if err != nil || pr.Exit != 0 {
				notes = append(notes, fmt.Sprintf("go mod download for merge-base %s: %v %s", p, err, tail(string(pr.Stderr), 3)))
			}
		}
		_ = os.Remove(filepath.Join(dir, "go.mod"))
		_ = os.Remove(filepath.Join(dir, "go.sum"))
		_ = os.Remove(dir)
	}
	return notes
}
