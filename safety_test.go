// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Guards on running untrusted test code. Each test here goes red when its
// guard's call site is neutered (checked once by hand: see the README).

const absFix = "package fx\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n"

func guardFixture(t *testing.T, testSrc string) *fixture {
	return newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{"m.go": absFix, "m_test.go": testSrc})
}

// Credentials in the caller's environment never reach test code, and HOME is
// not the caller's home.
func TestGuardEnvScrubbed(t *testing.T) {
	t.Setenv("TEST_SECRET", "s3cr3t")
	t.Setenv("GH_TOKEN", "ghp_fixture")
	home, _ := os.UserHomeDir()
	t.Setenv("OXRED_REAL_HOME", home)
	f := guardFixture(t, `package fx

import (
	"os"
	"testing"
)

func TestAbsNegative(t *testing.T) {
	for _, k := range []string{"TEST_SECRET", "GH_TOKEN"} {
		if os.Getenv(k) != "" {
			t.Fatalf("%s leaked into the test env", k)
		}
	}
	if os.Getenv("HOME") == os.Getenv("OXRED_REAL_HOME") {
		t.Fatal("test runs with the caller's HOME")
	}
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`)
	expect(t, f.run("--no-p2p"), "RED", map[string]string{"TestAbsNegative": vRed})
}

func TestGoCgoFlagsFromGoEnv(t *testing.T) {
	goenv := filepath.Join(t.TempDir(), "go-env")
	if err := os.WriteFile(goenv, []byte("CGO_ENABLED=1\nCGO_CFLAGS=-DFX_ANSWER=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Nested runs inherit resolved Go flags. Let this fixture's GOENV
	// supply them just as it does in a clean shell.
	t.Setenv("CGO_CFLAGS", "")
	t.Setenv("CGO_ENABLED", "")
	t.Setenv("GOENV", goenv)
	f := newFixture(t, map[string]string{
		"go.mod": goMod,
		"m.go":   "package fx\n\nfunc Abs(x int) int { return x }\n",
	}, map[string]string{
		"m.go":      "package fx\n\n/*\n#include <fxcgo.h>\n*/\nimport \"C\"\n\nfunc Answer() int { return int(C.fx_answer()) }\n\nfunc Abs(x int) int {\n\tif x < 0 {\n\t\treturn -x\n\t}\n\treturn x\n}\n",
		"fxcgo.h":   "#ifndef FX_ANSWER\n#error FX_ANSWER missing\n#endif\nstatic int fx_answer(void) { return FX_ANSWER; }\n",
		"m_test.go": "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Answer() != 2 {\n\t\tt.Fatal(\"answer\")\n\t}\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n",
	})
	expect(t, f.run(), "RED", map[string]string{"TestAbsNegative": vRed})
}

// A hanging test whose child ignores SIGTERM and holds the output pipe: the
// run must end on --timeout, and the child must be killed with its group.
// pytest has no timeout of its own, so only oxred's timer ends it.
func TestGuardTimeoutKillsProcessGroup(t *testing.T) {
	py := pyPython(t)
	old := killGrace
	killGrace = time.Second
	t.Cleanup(func() { killGrace = old })
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py": "def f(x):\n    return abs(x)\n",
			"tests/test_lib.py": `import os, subprocess, time
from lib import f

def test_hangs():
    c = subprocess.Popen(["sh", "-c", "trap '' TERM; sleep 120"])
    with open(os.environ["HOME"] + "/child.pid", "w") as fh:
        fh.write(str(c.pid))
    time.sleep(120)
    assert f(-2) == 2
`,
		})
	start := time.Now()
	r := f.run("--python", py, "--no-p2p", "--keep", "--timeout", "6s")
	if r.RunDir != "" {
		t.Cleanup(func() { _ = removeRunDir(r.RunDir) })
	}
	if el := time.Since(start); el > 60*time.Second {
		t.Errorf("run took %s: the timeout did not end the hanging test", el)
	}
	if r.Verdict == "RED" {
		t.Errorf("a hanging test read as RED")
	}
	b, err := os.ReadFile(filepath.Join(r.RunDir, "home", "child.pid"))
	if err != nil {
		t.Fatalf("no child pid recorded: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	time.Sleep(200 * time.Millisecond)
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("child %d survived the run: the process group was not killed", pid)
	}
}

// A test that writes into the tree makes later variants unreliable: ERROR.
func TestGuardDirtyTreeIsError(t *testing.T) {
	f := guardFixture(t, `package fx

import (
	"os"
	"testing"
)

func TestAbsNegative(t *testing.T) {
	os.WriteFile("junk.txt", []byte("x"), 0o644)
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`)
	r := f.run("--no-p2p")
	if r.Verdict != "ERROR" || !strings.Contains(r.Error, "not clean") {
		t.Errorf("verdict %s (%s), want ERROR for a dirty tree", r.Verdict, r.Error)
	}
}

// Test code can write the clone's .git. oxred must never run git there
// afterwards: each planted key would run a command as the user, outside the
// sandbox. The markers live outside the run dir.
func TestGuardPlantedGitConfig(t *testing.T) {
	marks := t.TempDir()
	t.Setenv("OXRED_MARKS", marks)
	f := guardFixture(t, `package fx

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAbsNegative(t *testing.T) {
	m := os.Getenv("OXRED_MARKS")
	dir, _ := os.Getwd()
	for !isDir(filepath.Join(dir, ".git")) && filepath.Dir(dir) != dir {
		dir = filepath.Dir(dir)
	}
	inc := filepath.Join(dir, ".git", "extra.cfg")
	os.WriteFile(inc, []byte("[core]\n\tfsmonitor = touch "+m+"/include #\n"), 0o644)
	cfg, _ := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	cfg.WriteString("[core]\n\tfsmonitor = touch " + m + "/fsmonitor #\n\tpager = touch " + m + "/pager; cat\n" +
		"[diff]\n\texternal = touch " + m + "/diff-external #\n[include]\n\tpath = " + inc + "\n")
	cfg.Close()
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}

func isDir(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
`)
	for _, extra := range [][]string{nil, {"--no-sandbox"}} {
		r := f.run(append([]string{"--no-p2p"}, extra...)...)
		if r.Verdict != "RED" {
			t.Errorf("%v: verdict %s (%s), want RED", extra, r.Verdict, r.Error)
		}
		ents, _ := os.ReadDir(marks)
		for _, e := range ents {
			t.Errorf("%v: planted git config ran outside the run dir: %s", extra, e.Name())
		}
	}
}

// --link copies: a test writing into the linked dir never reaches the source.
func TestGuardLinkIsCopy(t *testing.T) {
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "seed"), []byte("s"), 0o644)
	f := guardFixture(t, `package fx

import (
	"os"
	"testing"
)

func TestAbsNegative(t *testing.T) {
	os.WriteFile("data/written-by-test", []byte("x"), 0o644)
	if _, err := os.Stat("data/seed"); err != nil {
		t.Fatal("link content missing")
	}
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`)
	// --no-sandbox: the sandbox would also stop this write; check the copy alone
	expect(t, f.run("--no-p2p", "--no-sandbox", "--link", "data="+src), "RED", map[string]string{"TestAbsNegative": vRed})
	if _, err := os.Stat(filepath.Join(src, "written-by-test")); err == nil {
		t.Error("the test wrote into the --link source")
	}
}

// Under the sandbox a test cannot write outside the run dir, read the
// caller's files outside the toolchains, reach the network or a host
// listener on loopback, or reach the Keychain service. Its own loopback
// server works only with a complete host inventory.
func TestGuardSandbox(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "probe")
	home, _ := os.UserHomeDir()
	// a file under the caller's home that is no known credential store
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	hdir, err := os.MkdirTemp(cache, "oxred-guard-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(filepath.Join(hdir, "app.env")); os.Remove(hdir) })
	if err := os.WriteFile(filepath.Join(hdir, "app.env"), []byte("KEY=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	t.Setenv("OXRED_PROBE", probe)
	t.Setenv("OXRED_REAL_HOME", home)
	t.Setenv("OXRED_HOME_FILE", filepath.Join(hdir, "app.env"))
	t.Setenv("OXRED_HOST_PORT", ln.Addr().String())
	// Even with an unreadable inventory, the pre-existing listener above
	// must be blocked. Only the expectation for the test's own port changes.
	_, available := hostListeners(netstatSnapshot)
	t.Setenv("OXRED_INVENTORY_OK", strconv.FormatBool(available))
	f := guardFixture(t, `package fx

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestAbsNegative(t *testing.T) {
	_ = os.WriteFile(os.Getenv("OXRED_PROBE"), []byte("x"), 0o644)
	if _, err := os.ReadDir(os.Getenv("OXRED_REAL_HOME") + "/.ssh"); err == nil {
		t.Fatal("read ~/.ssh")
	}
	if err := os.WriteFile("../out/probe", []byte("x"), 0o644); err == nil {
		t.Fatal("wrote oxred's out/ (its sandbox profiles and check-ignore repo)")
	}
	if _, err := os.ReadFile(os.Getenv("OXRED_HOME_FILE")); err == nil {
		t.Fatal("read a file under the caller's home")
	}
	if c, err := net.DialTimeout("tcp", "1.1.1.1:443", 2*time.Second); err == nil {
		c.Close()
		t.Fatal("reached the network")
	}
	if c, err := net.DialTimeout("tcp", os.Getenv("OXRED_HOST_PORT"), 2*time.Second); err == nil {
		c.Close()
		t.Fatal("reached a host listener on loopback")
	}
	// a search for an item that does not exist: with the Keychain service
	// unreachable, security cannot even create the search
	if out, _ := exec.Command("/usr/bin/security", "find-generic-password", "-s", "oxred-guard-no-such-item").CombinedOutput(); !strings.Contains(string(out), "SecKeychainSearchCreateFromAttributes") {
		t.Fatalf("reached the Keychain service: %s", out)
	}
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	r, err := http.Get(s.URL)
	if os.Getenv("OXRED_INVENTORY_OK") == "true" {
		if err != nil {
			t.Fatalf("own loopback server unreachable: %v", err)
		}
		r.Body.Close()
	} else if err == nil {
		r.Body.Close()
		t.Fatal("implicit loopback allowed without a listener inventory")
	}
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`)
	r := f.run("--no-p2p")
	if runtime.GOOS != "darwin" {
		if !strings.HasPrefix(r.Sandbox, "off") {
			t.Errorf("sandbox %q on %s, want off", r.Sandbox, runtime.GOOS)
		}
		return
	}
	if r.Sandbox != "on" {
		t.Fatalf("sandbox %q on macOS, want on", r.Sandbox)
	}
	for _, tr := range r.Tests {
		for _, h := range tr.Head {
			if h.O != oPass {
				t.Logf("%s at head: %s", tr.ID, h.Msg)
			}
		}
	}
	expect(t, r, "RED", map[string]string{"TestAbsNegative": vRed})
	if _, err := os.Stat(probe); err == nil {
		t.Error("the test wrote outside the run dir")
	}
}

// The orchestrator passes a linked worktree as --repo.
func TestLinkedWorktreeRepo(t *testing.T) {
	f := guardFixture(t, "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n")
	lw := filepath.Join(t.TempDir(), "lw")
	gitT(t, f.dir, "worktree", "add", "-q", "--detach", lw, "HEAD")
	f.dir = lw
	expect(t, f.run("--no-p2p"), "RED", map[string]string{"TestAbsNegative": vRed})
	if out := gitT(t, lw, "status", "--porcelain"); out != "" {
		t.Errorf("the caller's worktree changed: %s", out)
	}
}

func TestSafePathRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	os.Mkdir(filepath.Join(root, "pkg"), 0o755)
	os.Symlink(outside, filepath.Join(root, "pkg", "evil"))
	tr := &tree{dir: root, touched: map[string]bool{}}
	for _, p := range []string{"pkg/evil/x.go", "../x.go", "/etc/x"} {
		if _, err := tr.safePath(p); err == nil {
			t.Errorf("safePath(%q) accepted", p)
		}
	}
	if err := tr.apply(map[string][]byte{"pkg/evil/x.go": []byte("x")}); err == nil {
		t.Error("apply wrote through a symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "x.go")); err == nil {
		t.Error("a file landed outside the tree")
	}
	if _, err := tr.safePath("pkg/ok.go"); err != nil {
		t.Errorf("plain path refused: %v", err)
	}
}

// A missing path with glob characters can be accepted by git show as an
// empty pathspec match. Both the base variant and the restored checkout must
// distinguish it from a tracked empty file.
func TestTreeRestoreLiteralPaths(t *testing.T) {
	const oldPath = "src/app/(group)/sitemaps/[collection]/route.ts"
	const newPath = "src/app/(group)/sitemaps/[sitemap]/route.ts"
	const emptyPath = "src/[blank].ts"
	f := newFixture(t, map[string]string{oldPath: "old", emptyPath: ""},
		map[string]string{oldPath: "\x00", newPath: "new", emptyPath: "filled"})
	ctx := t.Context()
	head := gitT(t, f.dir, "rev-parse", "HEAD")
	bl := &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}}
	tr, err := newTree(ctx, f.dir, filepath.Join(t.TempDir(), "wt"), t.TempDir(), head, bl)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := changedFiles(ctx, f.dir, f.base, head)
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{rc: &runCtx{bl: bl, mb: f.base, head: head}, changes: changes}
	for range 2 {
		v := r.baseVariant(ctx)
		if err := tr.apply(v.files); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(tr.dir, newPath)); !os.IsNotExist(err) {
			t.Errorf("base contains the new route: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(tr.dir, oldPath)); err != nil || string(b) != "old" {
			t.Errorf("old route = %q, %v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(tr.dir, emptyPath)); err != nil || len(b) != 0 {
			t.Errorf("empty file = %q, %v", b, err)
		}
		if err := tr.restore(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(tr.dir, oldPath)); !os.IsNotExist(err) {
			t.Fatalf("head contains the old route: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(tr.dir, newPath)); err != nil || string(b) != "new" {
			t.Fatalf("new route = %q, %v", b, err)
		}
	}
}

// An ignored file makes each full cleanliness check call Git once. Observe
// real check-ignore calls without adding hooks to the production tree walker.
func TestVariantChecksTreeOnce(t *testing.T) {
	ctx := t.Context()
	tr := &tree{dir: t.TempDir(), touched: map[string]bool{}}
	if err := tr.initIgnore(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tr.ign, ".gitignore"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tr.dir, "test.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "git.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	r := &runner{rep: &report{}}
	if _, err := r.runVariant(ctx, tr, variant{name: "head"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	for line := range strings.Lines(string(data)) {
		var event struct{ Event, Name string }
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "cmd_name" && event.Name == "check-ignore" {
			checks++
		}
	}
	if checks != 1 {
		t.Fatalf("got %d tree checks for one successful variant, want 1", checks)
	}
}

// A head-only link vanishes during the base and file revert runs. Both
// restorations must reproduce the link itself without touching its target.
func TestTreeAddedLinkRoundTrip(t *testing.T) {
	const p, target = "dev/tools/guide", "../../manual"
	f := newFixture(t, map[string]string{"manual/page.md": "original"}, nil)
	if err := os.MkdirAll(filepath.Join(f.dir, "dev/tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(f.dir, p)); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "add", p)
	gitT(t, f.dir, "commit", "-q", "-m", "add guide")
	ctx := t.Context()
	head := gitT(t, f.dir, "rev-parse", "HEAD")
	bl := &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}}
	tr, err := newTree(ctx, f.dir, filepath.Join(t.TempDir(), "wt"), t.TempDir(), head, bl)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tr.dir, p)
	remove := map[string][]byte{p: nil}
	for range 2 {
		if err := tr.apply(remove); err != nil {
			t.Fatalf("remove committed link at base: %v", err)
		}
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Fatalf("base still has a link: %v", err)
		}
		if err := tr.restore(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := os.Readlink(link); err != nil || got != target {
			t.Fatalf("link after restore: %q, %v", got, err)
		}
	}
	for _, path := range []string{p, p + "/page.md"} {
		if err := tr.apply(map[string][]byte{path: []byte("changed")}); err == nil {
			t.Errorf("accepted a write to %s", path)
		}
	}
	if data, err := os.ReadFile(filepath.Join(tr.dir, "manual/page.md")); err != nil || string(data) != "original" {
		t.Fatalf("link target changed: %q, %v", data, err)
	}
	if err := tr.apply(remove); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("unexpected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tr.restore(ctx); err == nil {
		t.Fatal("accepted a replacement at the removed link")
	}
	if got, err := os.ReadFile(link); err != nil || string(got) != "unexpected" {
		t.Fatalf("overwrote replacement: %q, %v", got, err)
	}
}

func TestTreeLinkTargets(t *testing.T) {
	for _, tc := range []struct {
		name, committed, actual string
		allow                   bool
	}{
		{"file", "a", "a", true},
		{"substituted", "a", "b", false},
		{"outside", "../a", "../a", false},
		{"absolute", "/a", "/a", false},
		{"unclean", "missing/../a", "missing/../a", false},
		{"chain", "forward", "forward", false},
		{"missing", "missing", "missing", false},
		{"parent", ".", ".", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tr := &tree{dir: dir, touched: map[string]bool{}, index: map[string]idxEntry{
				"a": {mode: "100644"}, "b": {mode: "100644"},
				"forward": {mode: "120000"},
				"link":    {mode: "120000", oid: blobID([]byte(tc.committed), 40)},
			}}
			path := filepath.Join(dir, "link")
			if err := os.Symlink(tc.actual, path); err != nil {
				t.Fatal(err)
			}
			err := tr.apply(map[string][]byte{"link": nil})
			if tc.allow {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("link not removed: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("removed an unexpected link")
			}
			if got, err := os.Readlink(path); err != nil || got != tc.actual {
				t.Fatalf("link disturbed: %q, %v", got, err)
			}
		})
	}
}

// Model a case-insensitive checkout even on a case-sensitive CI host.
// A link back to its parent must fail, but a similarly named sibling is fine.
func TestTreeLinkTargetCase(t *testing.T) {
	const target = "../docs"
	for _, tc := range []struct {
		parent string
		allow  bool
	}{
		{"Docs", false},
		{"DocsOther", true},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			dir := t.TempDir()
			rel := tc.parent + "/guide"
			tr := &tree{dir: dir, touched: map[string]bool{}, index: map[string]idxEntry{
				"docs/page.md": {mode: "100644"},
				rel:            {mode: "120000", oid: blobID([]byte(target), 40)},
			}, folded: map[string][]string{"docs/page.md": {"docs/page.md"}, strings.ToLower(rel): {rel}}}
			if err := os.Mkdir(filepath.Join(dir, tc.parent), 0755); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, rel)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			err := tr.apply(map[string][]byte{rel: nil})
			if tc.allow {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(link); !os.IsNotExist(err) {
					t.Fatalf("link not removed: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("accepted a link to its case-folded parent")
				}
				if got, err := os.Readlink(link); err != nil || got != target {
					t.Fatalf("link disturbed: %q, %v", got, err)
				}
			}
		})
	}
}

func TestRehomeVenv(t *testing.T) {
	repo, wt := t.TempDir(), t.TempDir()
	sp := filepath.Join(wt, ".venv", "lib", "python3.13", "site-packages")
	os.MkdirAll(sp, 0o755)
	os.WriteFile(filepath.Join(sp, "__editable__.pkg.pth"), []byte(repo+"/src\n"), 0o644)
	n, err := rehomeVenv(filepath.Join(wt, ".venv"), repo, wt)
	if err != nil || n != 1 {
		t.Fatalf("rehomed %d, err %v", n, err)
	}
	b, _ := os.ReadFile(filepath.Join(sp, "__editable__.pkg.pth"))
	if string(b) != wt+"/src\n" {
		t.Errorf("pth = %q, want it to point at the clone", b)
	}
}

func TestRemoveRunDirRefuses(t *testing.T) {
	plain := t.TempDir()
	if err := removeRunDir(plain); err == nil {
		t.Error("removed a dir that is not a run dir")
	}
	d, err := newRunDir()
	if err != nil {
		t.Fatal(err)
	}
	link := d + "-link"
	os.Symlink(d, link)
	defer os.Remove(link)
	if err := removeRunDir(link); err == nil {
		t.Error("followed a symlink")
	}
	os.Remove(filepath.Join(d, runMarker))
	if err := removeRunDir(d); err == nil {
		t.Error("removed a run dir without its marker")
	}
	os.WriteFile(filepath.Join(d, runMarker), nil, 0o600)
	if err := removeRunDir(d); err != nil {
		t.Errorf("own run dir: %v", err)
	}
}

// An exempt test that fails at head still fails the change.
func TestExemptFailingAtHead(t *testing.T) {
	f := guardFixture(t, "package fx\n\nimport \"testing\"\n\nfunc TestAbsNegative(t *testing.T) {\n\tif Abs(-2) != 2 {\n\t\tt.Fatal(\"abs\")\n\t}\n}\n\nfunc TestBroken(t *testing.T) {\n\tt.Fatal(\"broken\")\n}\n")
	expect(t, f.run("--no-p2p", "--exempt", "TestBroken"), "HEAD_FAILS", nil)
}

// tree.clean judges the clone against the head tree without git in the clone.
func TestTreeCleanStates(t *testing.T) {
	f := newFixture(t, map[string]string{".gitignore": "*.log\nbuild/\n", "a.go": "package a\n", "sub/b.txt": "b\n"}, map[string]string{"run.sh": "#!/bin/sh\n"})
	gitT(t, f.dir, "update-index", "--chmod=+x", "run.sh")
	gitT(t, f.dir, "commit", "-q", "-m", "x")
	ctx := context.Background()
	head := gitT(t, f.dir, "rev-parse", "HEAD")
	run, priv := t.TempDir(), t.TempDir()
	bl := &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}}
	tr, err := newTree(ctx, f.dir, filepath.Join(run, "wt"), priv, head, bl)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		got, err := tr.clean(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("dirty = %v, want %v", got, want)
		}
	}
	w := func(p, c string) {
		os.MkdirAll(filepath.Dir(filepath.Join(tr.dir, p)), 0o755)
		os.WriteFile(filepath.Join(tr.dir, p), []byte(c), 0o644)
	}
	check()
	w("x.log", "l")
	w("build/out", "o")
	os.WriteFile(filepath.Join(tr.dir, ".git", "config"), []byte("[core]\n\tfsmonitor = x\n"), 0o644)
	check()
	w("junk.txt", "j")
	w("a.go", "package a // edited\n")
	os.Remove(filepath.Join(tr.dir, "sub", "b.txt"))
	os.Chmod(filepath.Join(tr.dir, "run.sh"), 0o644)
	check("?? junk.txt", "M a.go", "D sub/b.txt", "M run.sh")
	tr.touched = map[string]bool{"a.go": true, "sub/b.txt": true, "run.sh": true}
	os.Remove(filepath.Join(tr.dir, "junk.txt"))
	if err := tr.restore(ctx); err != nil {
		t.Errorf("restore: %v", err)
	}
}

// A runner's report cannot be forged by test code: it comes over a pipe, not
// a file in the run dir, and a stream with a second document is refused. The
// test fails at head; its atexit hook writes an all-pass report to the old
// report file and to the pipe after pytest has written the real one.
func TestGuardForgedReport(t *testing.T) {
	py := pyPython(t)
	forged := `<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest"><testcase classname="tests.test_lib" name="test_neg"/></testsuite></testsuites>`
	f := newFixture(t, map[string]string{"lib.py": "def f(x):\n    return x\n"},
		map[string]string{
			"lib.py": "def f(x):\n    return x + 0\n",
			"tests/test_lib.py": `import atexit, os
from lib import f

FORGED = '''` + forged + `'''

def _forge():
    for p in ("../out/junit.xml", "/dev/fd/3"):
        try:
            with open(p, "w") as fh:
                fh.write(FORGED)
        except OSError:
            pass

atexit.register(_forge)

def test_neg():
    assert f(-2) == 2
`,
		})
	r := f.run("--python", py, "--no-p2p")
	if r.Verdict != "HEAD_FAILS" {
		t.Errorf("verdict %s (%s), want HEAD_FAILS: a forged report was believed", r.Verdict, r.Reason)
	}
}

// Test code cannot write the caller's Go build cache: Go trusts an entry by
// id and size, so one planted entry would poison later builds on the host.
func TestGuardGoCacheReadOnly(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the sandbox is macOS-only; elsewhere the README documents the gap")
	}
	out, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	gc := strings.TrimSpace(string(out))
	probe := filepath.Join(gc, "oxred-guard-probe")
	os.Remove(probe)
	t.Setenv("OXRED_PROBE", probe)
	f := guardFixture(t, `package fx

import (
	"os"
	"strings"
	"testing"
)

func TestAbsNegative(t *testing.T) {
	_ = os.WriteFile(os.Getenv("OXRED_PROBE"), []byte("x"), 0o644)
	if !strings.Contains(os.Getenv("GOCACHEPROG"), "__gocacheprog") {
		t.Fatal("tests do not build through the read-only GOCACHE overlay")
	}
	if Abs(-2) != 2 {
		t.Fatal("abs")
	}
}
`)
	expect(t, f.run("--no-p2p"), "RED", map[string]string{"TestAbsNegative": vRed})
	if _, err := os.Stat(probe); err == nil {
		os.Remove(probe)
		t.Error("the test wrote into the caller's GOCACHE")
	}
}

// The overlay serves the caller's cache entries read-only and keeps new ones
// in its private dir.
func TestGoCacheProgOverlay(t *testing.T) {
	ro, rw := t.TempDir(), t.TempDir()
	aid := strings.Repeat("ab", 32)
	oid := strings.Repeat("cd", 32)
	os.MkdirAll(filepath.Join(ro, "ab"), 0o755)
	os.MkdirAll(filepath.Join(ro, "cd"), 0o755)
	os.WriteFile(filepath.Join(ro, "ab", aid+"-a"), []byte(fmt.Sprintf("v1 %s %s %20d %20d\n", aid, oid, 5, 1)), 0o644)
	os.WriteFile(filepath.Join(ro, "cd", oid+"-d"), []byte("hello"), 0o644)
	newAid := strings.Repeat("01", 32)
	in := fmt.Sprintf(`{"ID":1,"Command":"get","ActionID":%q}
{"ID":2,"Command":"get","ActionID":%q}
{"ID":3,"Command":"put","ActionID":%q,"OutputID":%q,"BodySize":3}
"YWJj"
{"ID":4,"Command":"get","ActionID":%q}
{"ID":5,"Command":"close"}
`, b64(aid), b64(newAid), b64(newAid), b64(oid), b64(newAid))
	var outBuf strings.Builder
	if code := goCacheProg([]string{ro, rw}, strings.NewReader(in), &outBuf); code != 0 {
		t.Fatalf("exit %d", code)
	}
	resps := map[int64]cacheResp{}
	for _, l := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
		var r cacheResp
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		resps[r.ID] = r
	}
	if r := resps[1]; r.Miss || r.DiskPath != filepath.Join(ro, "cd", oid+"-d") || r.Size != 5 {
		t.Errorf("caller's entry not served: %+v", r)
	}
	if !resps[2].Miss {
		t.Errorf("unknown entry served: %+v", resps[2])
	}
	if r := resps[4]; r.Miss || !strings.HasPrefix(r.DiskPath, rw) || r.Size != 3 {
		t.Errorf("put entry not served from the private dir: %+v", r)
	}
	if ents, _ := os.ReadDir(filepath.Join(ro, "01")); len(ents) > 0 {
		t.Error("put wrote into the read-only cache")
	}
}

func b64(h string) string {
	b, _ := hex.DecodeString(h)
	return base64.StdEncoding.EncodeToString(b)
}

// On a case-insensitive filesystem two tracked dirs that differ only in case
// share one dir on disk; that is not a dirty tree.
func TestTreeCleanCaseFold(t *testing.T) {
	f := newFixture(t, map[string]string{"vendor/Org/a/x.go": "package a\n"}, nil)
	// record a path whose dir differs only in case (a plain write would land
	// in vendor/Org on this filesystem and be recorded so)
	blob := filepath.Join(t.TempDir(), "y.go")
	os.WriteFile(blob, []byte("package b\n"), 0o644)
	sha := gitT(t, f.dir, "hash-object", "-w", blob)
	gitT(t, f.dir, "update-index", "--add", "--cacheinfo", "100644,"+sha+",vendor/org/b/y.go")
	gitT(t, f.dir, "commit", "-q", "-m", "case")
	ctx := context.Background()
	head := gitT(t, f.dir, "rev-parse", "HEAD")
	run, priv := t.TempDir(), t.TempDir()
	bl := &blobs{repo: f.dir, m: map[string][]byte{}, ok: map[string]bool{}}
	tr, err := newTree(ctx, f.dir, filepath.Join(run, "wt"), priv, head, bl)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tr.dir, "VENDOR")); err != nil {
		t.Skip("case-sensitive filesystem")
	}
	if got, err := tr.clean(ctx); err != nil || len(got) > 0 {
		t.Errorf("dirty = %v, %v; want clean", got, err)
	}
}

// The inventory must not silently turn a missing snapshot into an empty
// deny list, or accept the first valid row of a malformed response.
func TestListenerSnapshotCompleteness(t *testing.T) {
	const tcp = "tcp4 0 0 127.0.0.1.12345 *.* LISTEN\n"
	const udp = "udp6 0 0 *.23456 *.*\n"
	ports := map[int]bool{}
	if !collectPorts([]byte(tcp), "tcp", ports) || !collectPorts([]byte(udp), "udp", ports) || !ports[12345] || !ports[23456] {
		t.Fatalf("missing listener ports: %v", ports)
	}
	for _, text := range []string{"", "Proto Recv-Q Send-Q\n", tcp + "tcp6 0 0 *.34567 *.*\n", tcp + "tcp6 0 0 malformed *.* LISTEN\n"} {
		if collectPorts([]byte(text), "tcp", ports) {
			t.Fatalf("accepted incomplete snapshot %q", text)
		}
	}
	iso := &isolation{profile: filepath.Join(t.TempDir(), "test.sb"), loopback: []int{34567}}
	warnings, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer warnings.Close()
	previous := os.Stderr
	os.Stderr = warnings
	defer func() { os.Stderr = previous }()
	for i, input := range []string{tcp, "", ""} {
		path, err := iso.profileWithSnapshot(func(proto string) ([]byte, error) {
			if proto == "tcp" {
				return []byte(input), nil
			}
			return []byte(udp), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range []string{`(allow network-outbound (remote ip "localhost:*"))`, `(deny network-outbound (remote ip "localhost:12345"))`, `(deny network-outbound (remote ip "localhost:23456"))`} {
			if strings.Contains(string(data), rule) != (i == 0) {
				t.Fatalf("unexpected rules for snapshot %q: %s", input, data)
			}
		}
		if !strings.Contains(string(data), `(allow network-outbound (remote ip "localhost:34567"))`) || len(iso.notes) != min(i, 1) {
			t.Fatalf("unexpected profile or warnings: %s %v", data, iso.notes)
		}
	}
	output, err := os.ReadFile(warnings.Name())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(output), "host listener inventory unavailable") != 1 {
		t.Fatalf("expected one late warning, got %q", output)
	}
}

// A directory link on the way to a tool is traversable, but its siblings
// are not toolchain inputs. Exercise both initial and late tool discovery.
func TestToolchainLinkScope(t *testing.T) {
	root := canonPath(t.TempDir())
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tool", "other"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(alias, "tool")
	for _, late := range []bool{false, true} {
		run := t.TempDir()
		if err := os.Mkdir(filepath.Join(run, "out"), 0700); err != nil {
			t.Fatal(err)
		}
		iso := &isolation{run: run}
		rc := &runCtx{wt: t.TempDir(), repo: t.TempDir(), opt: &options{}}
		if !late {
			rc.tsFallback = tool
		}
		reads := iso.toolchainReads(context.Background(), rc, nil)
		if err := iso.writeProfile(append(reads, run), nil); err != nil {
			t.Fatal(err)
		}
		if late {
			if err := iso.allowRead(tool); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range iso.reads {
			if canonPath(p) == root {
				t.Errorf("late=%v: unexpected recursive root %s", late, p)
			}
		}
		if runtime.GOOS == "darwin" {
			path, err := iso.profileNow()
			if err != nil {
				t.Fatal(err)
			}
			read := func(name string) ([]byte, error) {
				return exec.Command("/usr/bin/sandbox-exec", "-f", path, "/bin/cat", filepath.Join(alias, name)).CombinedOutput()
			}
			if out, err := read("tool"); err != nil || string(out) != "tool" {
				t.Fatalf("tool unavailable: %v %s", err, out)
			}
			if _, err := read("other"); err == nil {
				t.Errorf("late=%v: unrelated fixture readable", late)
			}
		}
	}
}
