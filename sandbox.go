// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The macOS sandbox profile for test code (sandbox-exec, SBPL; the last
// matching rule wins). What it enforces:
//
//   - writes: only the run dir and /dev, and not the run dir's out/ (oxred's
//     own state: the check-ignore repo, parse inputs);
//   - reads: denied under every user-data root (all of /Users, /Volumes, the
//     caller's per-user /var/folders dir, /private/tmp, /private/var/tmp),
//     then allowed back only for the run dir, the toolchains (GOROOT, the
//     module cache, GOCACHE read-only, node and python installs, this binary
//     for GOCACHEPROG), the caller's git object stores the clone borrows,
//     and absolute symlink targets inside --link copies. Everything outside
//     those roots (/usr, /System, /Library, /opt, /etc) stays readable;
//   - network: no outbound at all, except unix sockets inside the run dir and
//     loopback to ports nothing on the host listened on when the command
//     started (a test's own httptest server or port-0 listener); every host
//     listener (a browser debugging port, databases, dev servers) is denied,
//     re-read before each command; --loopback-port allows a port back;
//   - Mach services: no Keychain (SecurityServer/securityd), LaunchServices,
//     pasteboard or Apple Events. launchctl does not work inside any
//     sandbox-exec profile.

// userDataRoots are where the caller's data lives: reads there are denied
// unless allowed back.
func userDataRoots() []string {
	roots := []string{"/Users", "/Volumes", "/private/tmp", "/private/var/tmp"}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, canonPath(home))
	}
	if out, err := exec.Command("getconf", "DARWIN_USER_TEMP_DIR").Output(); err == nil {
		if t := strings.TrimSpace(string(out)); t != "" {
			roots = append(roots, filepath.Dir(canonPath(strings.TrimSuffix(t, "/")))) // .../T -> the user's folder (T, C, X)
		}
	}
	roots = append(roots, canonPath(os.TempDir()))
	return roots
}

func canonPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// toolchainReads lists what test runs must read outside the run dir.
func (iso *isolation) toolchainReads(ctx context.Context, rc *runCtx, goenv map[string]string) []string {
	var r []string
	for _, k := range []string{"GOROOT", "GOMODCACHE", "GOCACHE"} {
		if v := goenv[k]; v != "" {
			r = append(r, v)
		}
	}
	if exe, err := os.Executable(); err == nil {
		r = append(r, exe) // the GOCACHEPROG
	}
	if rc.tsFallback != "" {
		r = append(r, rc.tsFallback)
	}
	for name, b := range iso.bins {
		r = append(r, b)
		if name == "node" { // .../bin/node -> the install prefix (lib/node_modules, include)
			r = append(r, filepath.Dir(filepath.Dir(canonPath(b))))
		}
	}
	// Only grant the resolved Rust tools and selected installation.
	r = append(r, iso.rustReads()...)
	py := rc.python()
	if out, err := exec.CommandContext(ctx, py, "-c", "import sys; print(sys.prefix); print(sys.base_prefix); print(sys.executable)").Output(); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if l = strings.TrimSpace(l); filepath.IsAbs(l) {
				r = append(r, l)
			}
		}
	}
	if filepath.IsAbs(py) {
		r = append(r, py)
	}
	r = append(r, objectStores(ctx, rc.repo)...)
	r = append(r, linkTargets(rc.wt, rc.opt.links)...)
	return r
}

// rustReads: the resolved toolchain install directories a sandboxed cargo run
// reads. Only those, not all of RUSTUP_HOME: the caller's cargo home is denied
// separately, and the run no longer needs its shim.
func (iso *isolation) rustReads() []string {
	var r []string
	for _, t := range iso.rustTools {
		r = append(r, t.dirs...)
	}
	return r
}

// symlinkChain lists every symlink met while resolving p, component by
// component (a venv's bin/python -> a versionless install dir symlink -> the
// real install): reading through a link needs read access to the link itself.
func symlinkChain(p string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(p string, depth int)
	walk = func(p string, depth int) {
		if depth > 40 || !filepath.IsAbs(p) {
			return
		}
		cur := "/"
		parts := strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/")
		for i, seg := range parts {
			next := filepath.Join(cur, seg)
			fi, err := os.Lstat(next)
			if err != nil {
				return
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				if seen[next] {
					return
				}
				seen[next] = true
				out = append(out, next)
				t, err := os.Readlink(next)
				if err != nil {
					return
				}
				if !filepath.IsAbs(t) {
					t = filepath.Join(cur, t)
				}
				walk(filepath.Join(append([]string{t}, parts[i+1:]...)...), depth+1)
				return
			}
			cur = next
		}
	}
	walk(p, 0)
	return out
}

// objectStores: the clone reads the caller's objects through alternates.
func objectStores(ctx context.Context, repo string) []string {
	common, err := gitOut(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	var walk func(objs string, depth int)
	walk = func(objs string, depth int) {
		objs = canonPath(objs)
		if seen[objs] || depth > 5 {
			return
		}
		seen[objs] = true
		out = append(out, objs)
		b, err := os.ReadFile(filepath.Join(objs, "info", "alternates"))
		if err != nil {
			return
		}
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			if !filepath.IsAbs(l) {
				l = filepath.Join(objs, l)
			}
			walk(l, depth+1)
		}
	}
	walk(filepath.Join(common, "objects"), 0)
	return out
}

// linkTargets: absolute symlinks inside --link copies (a pnpm global store,
// a venv's python) must stay readable.
func linkTargets(wt string, links []string) []string {
	var out []string
	for _, l := range links {
		name, _, _ := strings.Cut(l, "=")
		root := filepath.Join(wt, name)
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&fs.ModeSymlink == 0 {
				return nil
			}
			if t, err := os.Readlink(p); err == nil && filepath.IsAbs(t) {
				out = append(out, t)
			}
			return nil
		})
	}
	return out
}

// An empty or unrecognised netstat response is not evidence that all
// loopback ports are free. Only open implicit loopback with both snapshots.
func netstatSnapshot(proto string) ([]byte, error) {
	return exec.Command("/usr/sbin/netstat", "-an", "-p", proto).Output()
}

func hostListeners(read func(string) ([]byte, error)) ([]int, bool) {
	seen := map[int]bool{}
	for _, proto := range []string{"tcp", "udp"} {
		out, err := read(proto)
		if err != nil || !collectPorts(out, proto, seen) {
			return nil, false
		}
	}
	var ports []int
	for p := range seen {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	return ports, true
}

func collectPorts(out []byte, proto string, seen map[int]bool) bool {
	sc := bufio.NewScanner(bytes.NewReader(out))
	found := false
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || !strings.HasPrefix(f[0], proto) {
			continue
		}
		if len(f) < 5 || (proto == "tcp" && len(f) < 6) {
			return false
		}
		if proto == "tcp" && f[5] != "LISTEN" {
			continue
		}
		local := f[3]
		i := strings.LastIndexByte(local, '.')
		if i < 0 {
			return false
		}
		if proto == "udp" && local[i+1:] == "*" {
			continue // unbound datagram socket
		}
		port, err := strconv.Atoi(local[i+1:])
		if err != nil || port < 1 || port > 65535 {
			return false
		}
		seen[port] = true
		found = true
	}
	return found && sc.Err() == nil
}

func sbString(s string) string {
	return strconv.Quote(s) // SBPL strings take the same escapes for " and \
}

// sbPaths renders (subpath ...) filters, dropping paths under another one.
func sbPaths(kind string, paths []string) string {
	ps := map[string]bool{}
	for _, p := range paths {
		if p != "" && filepath.IsAbs(p) {
			ps[canonPath(p)] = true
			ps[filepath.Clean(p)] = true
		}
	}
	var keep []string
	for p := range ps {
		keep = append(keep, p)
	}
	sort.Strings(keep)
	var b strings.Builder
	var last string
	for _, p := range keep {
		if last != "" && (p == last || strings.HasPrefix(p, last+"/")) {
			continue
		}
		last = p
		fmt.Fprintf(&b, " (%s %s)", kind, sbString(p))
	}
	return b.String()
}

func ancestors(paths []string) []string {
	set := map[string]bool{}
	for _, p := range paths {
		for _, q := range []string{filepath.Clean(p), canonPath(p)} {
			for d := filepath.Dir(q); d != "/" && d != "."; d = filepath.Dir(d) {
				set[d] = true
			}
		}
	}
	var out []string
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// deniedMach are Mach services test code has no business reaching.
var deniedMach = []string{
	"com.apple.SecurityServer", "com.apple.securityd", "com.apple.securityd.xpc", "com.apple.security.agent",
	"com.apple.coreservices.launchservicesd", "com.apple.lsd.mapdb", "com.apple.lsd.modifydb", "com.apple.lsd.open",
	"com.apple.pasteboard.1", "com.apple.coreservices.appleevents",
}

func (iso *isolation) writeProfile(reads []string, loopback []int) error {
	run := canonPath(iso.run)
	out := filepath.Join(run, "out")
	// Reject a toolchain root that would reopen an entire user-data tree.
	roots := userDataRoots()
	protectedRoots := roots
	if iso.callerCargoHome != "" {
		protectedRoots = append(protectedRoots, iso.callerCargoHome)
	}
	for _, grant := range iso.rustReads() {
		for _, protected := range protectedRoots {
			if rel, err := filepath.Rel(canonPath(grant), canonPath(protected)); err == nil && filepath.IsLocal(rel) {
				return &envError{msg: "Rust toolchain read grant covers user data: " + grant, brief: "unsafe Rust toolchain root"}
			}
		}
	}
	iso.reads = reads
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	fmt.Fprintf(&b, "(deny file-write*)\n(allow file-write*%s (subpath \"/dev\"))", sbPaths("subpath", []string{run}))
	fmt.Fprintf(&b, "\n(deny file-write*%s)\n", sbPaths("subpath", []string{out}))
	fmt.Fprintf(&b, "(deny file-read*%s)\n", sbPaths("subpath", roots))
	fmt.Fprintf(&b, "(allow file-read*%s)\n", sbPaths("subpath", reads))
	// A link on the way to a tool needs traversal, not recursive access
	// to its destination. Recompute these literals for late additions too.
	links := map[string]bool{}
	for _, p := range reads {
		for _, link := range symlinkChain(p) {
			if !links[link] {
				fmt.Fprintf(&b, "(allow file-read* (literal %s))\n", sbString(link))
				links[link] = true
			}
		}
	}
	if iso.callerCargoHome != "" {
		fmt.Fprintf(&b, "(deny file-read*%s)\n", sbPaths("subpath", []string{iso.callerCargoHome}))
	}
	var lits strings.Builder
	for _, a := range ancestors(reads) {
		fmt.Fprintf(&lits, " (literal %s)", sbString(a))
	}
	if lits.Len() > 0 {
		fmt.Fprintf(&b, "(allow file-read-metadata%s)\n", lits.String())
	}
	b.WriteString("(deny mach-lookup")
	for _, m := range deniedMach {
		fmt.Fprintf(&b, " (global-name %s)", sbString(m))
	}
	b.WriteString(")\n(deny appleevent-send)\n(deny job-creation)\n")
	fmt.Fprintf(&b, "(deny network-outbound)\n(allow network-outbound (remote unix-socket%s))\n", sbPaths("subpath", []string{run}))
	iso.loopback = loopback
	iso.params = nil
	// in out/: the profile denies writes there, so test code cannot rewrite
	// the profile later runs use
	iso.profileBase = b.String()
	iso.profile = filepath.Join(out, "sandbox.sb")
	_, err := iso.profileNow()
	return err
}

// allowRead adds a toolchain root resolved after the profile was built (the
// TypeScript fallback, installed on first need) to what test runs may read.
func (iso *isolation) allowRead(p string) error {
	if iso.profile == "" || p == "" {
		return nil
	}
	iso.mu.Lock()
	defer iso.mu.Unlock()
	iso.reads = append(iso.reads, p)
	return iso.writeProfile(iso.reads, iso.loopback)
}

// profileNow writes the profile for the next command: the base plus a deny
// for every port the host listens on at this moment, so test code reaches
// only listeners it opened itself (SBPL has no port ranges, and enumerating
// the ephemeral range as an allow list costs 1-3 s of profile compile per
// command). --loopback-port ports are allowed back.
func (iso *isolation) profileNow() (string, error) {
	return iso.profileWithSnapshot(netstatSnapshot)
}

func (iso *isolation) profileWithSnapshot(read func(string) ([]byte, error)) (string, error) {
	var b strings.Builder
	b.WriteString(iso.profileBase)
	ports, ok := hostListeners(read)
	if ok {
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
	} else {
		const note = "host listener inventory unavailable: loopback restricted to --loopback-port"
		if !slices.Contains(iso.notes, note) {
			iso.notes = append(iso.notes, note)
			if iso.seq > 0 {
				fmt.Fprintln(os.Stderr, "oxred:", note)
			}
		}
	}
	for _, p := range ports {
		fmt.Fprintf(&b, "(deny network-outbound (remote ip \"localhost:%d\"))\n", p)
	}
	for _, p := range iso.loopback {
		fmt.Fprintf(&b, "(allow network-outbound (remote ip \"localhost:%d\"))\n", p)
	}
	iso.seq++
	p := filepath.Join(filepath.Dir(iso.profile), fmt.Sprintf("sandbox-%d.sb", iso.seq))
	return p, os.WriteFile(p, []byte(b.String()), 0o400)
}
