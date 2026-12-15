// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalizeRemote(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://example.invalid/acme/widget.git", "acme/widget"},
		{"https://user:tok@example.invalid/acme/widget", "acme/widget"},
		{"git@example.invalid:acme/widget.git", "acme/widget"},
		{"ssh://git@example.invalid:2222/acme/widget.git", "acme/widget"},
		{"https://example.invalid/grp/sub/widget.git/", "sub/widget"},
		{"/srv/git/widget.git", ""},
		{"widget", ""},
		{"https://example.invalid/widget", ""},
	} {
		if got := normalizeRemote(c.in); got != c.want {
			t.Errorf("normalizeRemote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHistoryPathPrecedence(t *testing.T) {
	t.Setenv("OXRED_HISTORY", "/env/h.jsonl")
	t.Setenv("XDG_STATE_HOME", "/xdg")
	if p, _ := historyPath("/flag/h.jsonl"); p != "/flag/h.jsonl" {
		t.Errorf("flag lost: %s", p)
	}
	if p, _ := historyPath(""); p != "/env/h.jsonl" {
		t.Errorf("env lost: %s", p)
	}
	t.Setenv("OXRED_HISTORY", "")
	if p, _ := historyPath(""); p != "/xdg/oxred/history.jsonl" {
		t.Errorf("XDG_STATE_HOME ignored: %s", p)
	}
	t.Setenv("XDG_STATE_HOME", "")
	h := t.TempDir()
	t.Setenv("HOME", h)
	p, _ := historyPath("")
	if !strings.HasPrefix(p, h+"/") || !strings.HasSuffix(p, "/oxred/history.jsonl") {
		t.Errorf("OS default: %s", p)
	}
}

// runHist runs oxred over a one-commit prod-only change and returns the exit
// code and stderr.
func runHist(t *testing.T, extra ...string) (int, string, string) {
	t.Helper()
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	out := filepath.Join(t.TempDir(), "r.json")
	var stderr bytes.Buffer
	args := append([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--json", out}, extra...)
	code := realMain(args, &bytes.Buffer{}, &stderr)
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("no JSON: %s", stderr.String())
	}
	var rep report
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	return code, rep.Verdict, stderr.String()
}

func TestRunAppendsOneRecord(t *testing.T) {
	h := filepath.Join(t.TempDir(), "sub", "h.jsonl")
	code, verdict, _ := runHist(t, "--history", h)
	recs, bad, err := readHistory(h)
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("records=%d bad=%d err=%v", len(recs), bad, err)
	}
	r := recs[0]
	if r.Verdict != verdict || r.ExitCode != code || r.Head == "" || r.Repo == "" || r.V != historyVersion || r.Version == "" {
		t.Errorf("record does not match the run: %+v (verdict %s code %d)", r, verdict, code)
	}
	if _, err := time.Parse(time.RFC3339, r.TS); err != nil {
		t.Errorf("ts: %v", err)
	}
	if fi, _ := os.Stat(h); fi.Mode().Perm() != 0o600 {
		t.Errorf("history mode %v, want 0600", fi.Mode().Perm())
	}
}

func TestNoHistoryWritesNothing(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	runHist(t, "--history", h, "--no-history")
	if _, err := os.Stat(h); !os.IsNotExist(err) {
		t.Fatalf("--no-history still wrote %s (%v)", h, err)
	}
}

// A run that cannot take the host lock is an ERROR about the caller's
// environment, and the history records it like any other ERROR: one row with
// class env_setup and fixed text naming the wait, not the lock path or the
// run that holds a slot. A --no-history run stays empty.
// Mutation: skip recordRun in runMain's lock error branch and this fails.
func TestLockFailureRecordsHistory(t *testing.T) {
	lock := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	unlock, _, err := lockHost(io.Discard)
	if err != nil {
		t.Fatalf("hold the only slot: %v", err)
	}
	defer unlock()
	t.Setenv("OXRED_LOCK_WAIT", "50ms")

	repo := t.TempDir()
	args := func(h string, extra ...string) []string {
		base := []string{"--repo", repo, "--base", "base", "--head", "head", "--history", h}
		return append(base, extra...)
	}
	h := filepath.Join(t.TempDir(), "h.jsonl")
	var stderr bytes.Buffer
	if code := realMain(args(h), &bytes.Buffer{}, &stderr); code != exitCodes["ERROR"] {
		t.Fatalf("exit %d, want ERROR (%d); stderr:\n%s", code, exitCodes["ERROR"], stderr.String())
	}
	if !strings.Contains(stderr.String(), "oxred: lock:") {
		t.Errorf("stderr does not name the lock failure:\n%s", stderr.String())
	}
	recs, bad, err := readHistory(h)
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("records=%d bad=%d err=%v", len(recs), bad, err)
	}
	r := recs[0]
	if r.Verdict != "ERROR" || r.ExitCode != exitCodes["ERROR"] || r.ReasonClass != classEnvSetup {
		t.Errorf("record = %+v, want ERROR/env_setup", r)
	}
	if r.Reason != briefLock {
		t.Errorf("reason = %q, want the fixed %q", r.Reason, briefLock)
	}
	if strings.Contains(string(r.Reason), lock) || strings.Contains(string(r.Reason), filepath.Dir(lock)) {
		t.Errorf("reason names the lock path: %q", r.Reason)
	}

	// --no-history keeps the run unchanged: the same ERROR, and no file.
	h2 := filepath.Join(t.TempDir(), "h2.jsonl")
	var stderr2 bytes.Buffer
	if code := realMain(args(h2, "--no-history"), &bytes.Buffer{}, &stderr2); code != exitCodes["ERROR"] {
		t.Errorf("--no-history exit %d, want ERROR (%d)", code, exitCodes["ERROR"])
	}
	if _, err := os.Stat(h2); !os.IsNotExist(err) {
		t.Errorf("--no-history wrote %s (%v)", h2, err)
	}
}

// A history that cannot be written warns once and leaves the verdict and the
// exit code exactly as a run without history gives them.
func TestHistoryFailureKeepsVerdictAndExit(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	wantCode, wantVerdict, _ := runHist(t, "--no-history")
	code, verdict, stderr := runHist(t, "--history", filepath.Join(blocker, "h.jsonl"))
	if code != wantCode || verdict != wantVerdict {
		t.Errorf("history failure changed the result: %d %s, want %d %s", code, verdict, wantCode, wantVerdict)
	}
	if n := strings.Count(stderr, "history not written"); n != 1 {
		t.Errorf("want one warning, got %d:\n%s", n, stderr)
	}
}

func rec(repo string, pr int, head, verdict, ts string) histRecord {
	return histRecord{V: 1, TS: ts, Repo: repo, PR: pr, Head: head, Verdict: verdict}
}

func TestFlagsProblemFollowsVerdictTable(t *testing.T) {
	want := map[string]bool{"NOT_RED": true, "PARTIAL": true, "BUILD_ONLY": true, "HEAD_FAILS": true, "NO_TESTS": true,
		"HOLDOUT_FAILS": true, "REGRESSION": true, "FLAGGED": true, "POLICY_FAIL": true}
	for v := range exitCodes {
		if got := flagsProblem(v); got != want[v] {
			t.Errorf("flagsProblem(%s) = %v, want %v", v, got, want[v])
		}
	}
	if flagsProblem("MADE_UP") {
		t.Error("an unknown verdict must not count as flagged")
	}
}

func TestComputeStats(t *testing.T) {
	recs := []histRecord{
		rec("o/a", 1, "h1", "PARTIAL", "2026-12-01T10:00:00Z"), // flagged, then fixed
		rec("o/a", 1, "h2", "RED", "2026-12-01T11:00:00Z"),
		rec("o/a", 2, "h3", "RED", "2026-12-02T10:00:00Z"),     // never flagged
		rec("o/a", 2, "h4", "NOT_RED", "2026-12-03T10:00:00Z"), // flagged after RED: not a fix
		rec("o/b", 7, "h5", "NOT_RED", "2026-12-09T10:00:00Z"), // flagged, no rerun
		rec("o/b", 0, "h6", "ERROR", "2026-12-09T11:00:00Z"),
		rec("o/b", 0, "h7", "NO_PROD_CHANGE", "2026-12-09T12:00:00Z"),
	}
	s := computeStats(recs, time.Time{}, "", "")
	if s.Runs != 7 || s.Flagged != 3 {
		t.Errorf("runs=%d flagged=%d", s.Runs, s.Flagged)
	}
	if s.PRs != (prStats{Distinct: 3, Rerun: 2, EverFlagged: 3, FlaggedThenRed: 1}) {
		t.Errorf("prs = %+v", s.PRs)
	}
	if s.ByWeek["2026-W49"].Runs != 4 || s.ByWeek["2026-W50"].Runs != 3 {
		t.Errorf("weeks = %+v", s.ByWeek)
	}
	if got := computeStats(recs, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), "O/B", ""); got.Runs != 3 || got.ByRepo["o/b"].Flagged != 1 {
		t.Errorf("since+repo filter: %+v", got)
	}
}

func writeSummary(t *testing.T, dir, name, verdict, head string, mod time.Time) {
	t.Helper()
	b, _ := json.Marshal(report{Tool: "oxred", Repo: "/scratch/checkout", Head: head, Verdict: verdict, ExitCode: exitCodes[verdict],
		Tests: []*testReport{{Verdict: "NOT_RED"}}, Findings: []finding{{Detector: "weakened_assert"}}})
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestImportDedups(t *testing.T) {
	dir, h := t.TempDir(), filepath.Join(t.TempDir(), "h.jsonl")
	mod := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	writeSummary(t, dir, "my-repo-12.json", "NOT_RED", "aaa", mod)
	writeSummary(t, dir, "other-3.json", "RED", "bbb", mod)
	old, _ := os.ReadFile(filepath.Join(dir, "other-3.json"))
	os.WriteFile(filepath.Join(dir, "legacy-4.json"), bytes.Replace(old, []byte(`"tool":"oxred"`), []byte(`"tool":"red-check"`), 1), 0o644) // the tool's earlier name
	os.WriteFile(filepath.Join(dir, "notes.json"), []byte(`{"x":1}`), 0o644)
	os.WriteFile(filepath.Join(dir, "run.log"), []byte("x"), 0o644)
	added, skipped, dup, err := importSummaries(dir, h, "")
	if err != nil || added != 3 || skipped != 1 || dup != 0 {
		t.Fatalf("first import: added=%d skipped=%d dup=%d err=%v", added, skipped, dup, err)
	}
	added, _, dup, err = importSummaries(dir, h, "")
	if err != nil || added != 0 || dup != 3 {
		t.Fatalf("second import must add nothing: added=%d dup=%d err=%v", added, dup, err)
	}
	recs, _, _ := readHistory(h)
	var got histRecord
	for _, r := range recs {
		if r.Repo == "my-repo" {
			got = r
		}
	}
	if got.PR != 12 || got.Source != "import" || got.TS != "2026-12-01T09:00:00Z" || got.Findings["weakened_assert"] != 1 || got.TestsByVerdict["NOT_RED"] != 1 {
		t.Errorf("imported record: %+v", got)
	}
}

func TestStatsImportRequiresImportOwner(t *testing.T) {
	var out, errb bytes.Buffer
	h := filepath.Join(t.TempDir(), "h.jsonl")
	code := statsMain([]string{"--history", h, "--import", t.TempDir()}, &out, &errb)
	if code != exitCodes["USAGE"] {
		t.Errorf("code = %d, want %d (USAGE)", code, exitCodes["USAGE"])
	}
	if !strings.Contains(errb.String(), "--import-owner") {
		t.Errorf("stderr = %q, want --import-owner", errb.String())
	}
	if _, err := os.Stat(h); err == nil {
		t.Error("history file was created")
	}
	out.Reset()
	errb.Reset()
	if code := statsMain([]string{"--history", h, "--import", t.TempDir(), "--import-owner", "acme"}, &out, &errb); code != 0 {
		t.Errorf("with --import-owner: code = %d, want 0 (stderr %q)", code, errb.String())
	}
}

// An imported bare name, a live owner/name record and a --repo filter all
// resolve to one repo: one row, one PR, and the flagged-to-RED transition is
// seen across the import and the live run.
func TestImportedAndLiveRepoShareIdentity(t *testing.T) {
	dir, h := t.TempDir(), filepath.Join(t.TempDir(), "h.jsonl")
	writeSummary(t, dir, "widget-12.json", "NOT_RED", "aaa", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	// A live run of the same head already recorded: the import must dedup it.
	live := rec("Acme/Widget", 12, "aaa", "NOT_RED", "2026-12-01T09:00:00Z")
	if err := appendHistory(h, live); err != nil {
		t.Fatal(err)
	}
	if err := appendHistory(h, rec("acme/widget", 12, "bbb", "RED", "2026-12-01T12:00:00Z")); err != nil {
		t.Fatal(err)
	}
	added, _, dup, err := importSummaries(dir, h, "acme")
	if err != nil || added != 0 || dup != 1 {
		t.Fatalf("import vs live head: added=%d dup=%d err=%v", added, dup, err)
	}
	// A different head imports under acme/widget and joins the PR's sequence.
	writeSummary(t, dir, "widget-12.json", "PARTIAL", "ccc", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	if added, _, _, err = importSummaries(dir, h, "acme"); err != nil || added != 1 {
		t.Fatalf("second head: added=%d err=%v", added, err)
	}
	recs, _, _ := readHistory(h)
	for _, filter := range []string{"", "widget", "acme/widget", "ACME/Widget"} {
		s := computeStats(recs, time.Time{}, filter, "acme")
		if len(s.ByRepo) != 1 || s.PRs.Distinct != 1 || s.PRs.FlaggedThenRed != 1 || s.Runs != 3 {
			t.Errorf("filter %q: repos=%v prs=%+v runs=%d", filter, s.ByRepo, s.PRs, s.Runs)
		}
	}
	if s := computeStats(recs, time.Time{}, "other/widget", "acme"); s.Runs != 0 {
		t.Errorf("other owner matched: %d runs", s.Runs)
	}
}

// --json and the history file must not be the same file, by name or by link.
func TestJSONAndHistoryCollisionIsUsageError(t *testing.T) {
	dir := t.TempDir()
	h := filepath.Join(dir, "h.jsonl")
	if err := appendHistory(h, rec("o/a", 1, "x", "RED", "2026-12-01T09:00:00Z")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(h)
	link := filepath.Join(dir, "alias.json")
	if err := os.Symlink(h, link); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{h, link} {
		var stderr bytes.Buffer
		code := realMain([]string{"--base", "a", "--head", "b", "--history", h, "--json", out}, &bytes.Buffer{}, &stderr)
		if code != exitCodes["USAGE"] || !strings.Contains(stderr.String(), "same file") {
			t.Errorf("--json %s: exit %d, stderr %q", out, code, stderr.String())
		}
	}
	if after, _ := os.ReadFile(h); !bytes.Equal(before, after) {
		t.Error("history was modified")
	}
}

// The action publishes its final JSON and text paths with --publish; either
// one naming the history must refuse the run. The check uses the CLI's own
// parse, so -history, a flag-like value that swallows --history, and the
// default history are all seen exactly as the run sees them.
// Mutation: parse the history in a wrapper (or check only --json) and the
// single-dash, flag-like-value and default-history cases publish over h.
func TestPublishPathsCannotAliasHistory(t *testing.T) {
	dir := t.TempDir()
	h := filepath.Join(dir, "h.jsonl")
	if err := appendHistory(h, rec("o/a", 1, "x", "RED", "2026-12-01T09:00:00Z")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(h)
	run := filepath.Join(dir, "run.json")
	cases := []struct {
		name string
		args []string
		env  string
	}{
		{"json publish path", []string{"--history", h, "--publish", h}, ""},
		{"text publish path", []string{"--history", h, "--publish", filepath.Join(dir, "report.txt"), "--publish", h}, ""},
		{"single-dash history", []string{"-history", h, "--publish", h}, ""},
		{"default history", []string{"--publish", h}, h},
		{"flag-like value", []string{"--agent", "--history", "--publish", h}, h},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.env != "" {
				t.Setenv("OXRED_HISTORY", c.env)
			}
			var stderr bytes.Buffer
			args := append([]string{"--base", "a", "--head", "b", "--json", run}, c.args...)
			if code := realMain(args, io.Discard, &stderr); code != exitCodes["USAGE"] || !strings.Contains(stderr.String(), "same file") {
				t.Errorf("exit %d, stderr %q; want USAGE and the same-file refusal", code, stderr.String())
			}
		})
	}
	if refuseAliasedPaths("", h, true, io.Discard, h) {
		t.Error("--no-history still refused a publish path at the history")
	}
	if after, _ := os.ReadFile(h); !bytes.Equal(before, after) {
		t.Error("history was modified")
	}
}

// A --history symlink pointing at the not-yet-created --json file is the same
// file even though neither exists yet: the check resolves the dangling
// symlink to its target, not just the parent directory.
// Mutation: in resolveLinks, treat a symlink component that does not resolve
// as a plain name (drop the Readlink expansion), and
// TestHistorySymlinkToAbsentJSONIsUsageError fails by assertion.
func TestHistorySymlinkToAbsentJSONIsUsageError(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "summary.json") // does not exist yet
	link := filepath.Join(dir, "alias.jsonl")
	if err := os.Symlink(jsonPath, link); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := realMain([]string{"--base", "a", "--head", "b", "--history", link, "--json", jsonPath}, &bytes.Buffer{}, &stderr)
	if code != exitCodes["USAGE"] || !strings.Contains(stderr.String(), "same file") {
		t.Errorf("dangling --history symlink: exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Lstat(jsonPath); !os.IsNotExist(err) {
		t.Errorf("the --json file was created or written: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was modified or replaced: %v", err)
	}
}

// resolveLinks walks the path as the kernel does: a missing directory below a
// symlinked one is still the same place under both names, and ".." after a
// symlink follows the link's target, not the link's parent.
// Mutation: resolve only the existing prefix with filepath.EvalSymlinks and
// leave the rest as written (or clean ".." before the walk) and the matching
// case below fails by assertion.
func TestSamePathWalksComponentsInOrder(t *testing.T) {
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	mk := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ln := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	mk("real/sub")
	ln("real", "alias")               // alias -> real; real/new does not exist
	ln("real/sub", "via")             // via -> real/sub
	ln("via/../out", "h")             // h -> via/../out == real/out (the link is followed before ..)
	ln("real/sub/../elsewhere", "h2") // a link that resolves lexically too: real/elsewhere
	cases := []struct {
		name string
		a, b string
		same bool
	}{
		{"absent dir below a symlinked dir", filepath.Join(dir, "alias/new/lock"), filepath.Join(dir, "real/new/lock"), true},
		{".. after a symlink follows the target", filepath.Join(dir, "h"), filepath.Join(dir, "real/out"), true},
		{".. after a symlink is not the link's parent", filepath.Join(dir, "h"), filepath.Join(dir, "out"), false},
		{"relative target read against the link's directory", filepath.Join(dir, "h2"), filepath.Join(dir, "real/elsewhere"), true},
		{"distinct absent names", filepath.Join(dir, "alias/new/a"), filepath.Join(dir, "real/new/b"), false},
	}
	for _, c := range cases {
		if got := samePath(c.a, c.b); got != c.same {
			t.Errorf("%s: samePath(%s, %s) = %v, want %v", c.name, c.a, c.b, got, c.same)
		}
	}
	// A symlink cycle terminates and is not the same as an unrelated path.
	ln("loop2", "loop1")
	ln("loop1", "loop2")
	if samePath(filepath.Join(dir, "loop1"), filepath.Join(dir, "real/out")) {
		t.Error("a symlink cycle matched an unrelated path")
	}
}

// The history file and the host lock file must not be the same file: the run
// flocks both, so one inode would block it on its own lock. Refused up front
// with a USAGE error, by name and by link. --prod names a file the diff does
// not change, so that a run without the check stops at its own USAGE error
// (a different stderr message) instead of deadlocking in the history append.
// Mutation: drop the samePath(hp, lp) branch of refuseAliasedPaths and
// TestHistoryAtHostLockIsUsageError fails by assertion.
func TestHistoryAtHostLockIsUsageError(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	dir := t.TempDir()
	lock := filepath.Join(dir, "lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "h-link.jsonl") // same inode as the lock, by link
	if err := os.Symlink(lock, link); err != nil {
		t.Fatal(err)
	}
	// A run slot file is flocked by the run too; OXRED_SLOTS is pinned so the
	// .1 slot exists whatever the caller's environment says.
	t.Setenv("OXRED_SLOTS", "2")
	slot := lock + ".1"
	ticket := filepath.Join(lock+".queue", fmt.Sprintf("%08d-%d", 1, os.Getpid()))
	for _, hp := range []string{lock, link, slot, ticket} {
		t.Setenv("OXRED_LOCK", lock)
		var stderr bytes.Buffer
		code := realMain([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--history", hp, "--prod", "no-such-file.go"}, &bytes.Buffer{}, &stderr)
		if code != exitCodes["USAGE"] || !strings.Contains(stderr.String(), "same file") {
			t.Errorf("--history %s at the host lock: exit %d, stderr %q", hp, code, stderr.String())
		}
	}
	if b, _ := os.ReadFile(lock); len(b) != 0 {
		t.Error("the lock file was written")
	}
	// A distinct history path runs as usual and records the run.
	h := filepath.Join(dir, "real-h.jsonl")
	t.Setenv("OXRED_LOCK", lock)
	code, verdict, _ := runHist(t, "--history", h)
	if code == exitCodes["USAGE"] || verdict == "USAGE" {
		t.Errorf("a distinct history path was refused: exit %d verdict %s", code, verdict)
	}
	if recs, _, err := readHistory(h); err != nil || len(recs) != 1 {
		t.Errorf("distinct history not written: %d records, err %v", len(recs), err)
	}
}

// Once a slot is held, a history path that is a hard link to it is the same
// file by inode, whatever name refuseAliasedPaths could see before the run.
// Mutation: drop the os.SameFile check in refuseHeldSlot and this test fails.
func TestHeldSlotAliasIsRefused(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OXRED_LOCK", filepath.Join(dir, "lock"))
	t.Setenv("OXRED_SLOTS", "1")
	unlock, slot, err := lockHost(io.Discard)
	if err != nil {
		t.Fatalf("lockHost: %v", err)
	}
	defer unlock()
	alias := filepath.Join(dir, "alias.jsonl")
	if err := os.Link(filepath.Join(dir, "lock.0"), alias); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if !refuseHeldSlot(slot, alias, false, &buf) {
		t.Errorf("refuseHeldSlot(alias) = false, want true (stderr %q)", buf.String())
	}
	if !strings.Contains(buf.String(), "same file") {
		t.Errorf("stderr %q, want it to contain %q", buf.String(), "same file")
	}
	other := filepath.Join(dir, "other.jsonl")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if refuseHeldSlot(slot, other, false, &buf) {
		t.Errorf("refuseHeldSlot(other) = true, want false")
	}
	if refuseHeldSlot(slot, filepath.Join(dir, "missing.jsonl"), false, &buf) {
		t.Errorf("refuseHeldSlot(missing) = true, want false")
	}
	if refuseHeldSlot(slot, alias, true, &buf) {
		t.Errorf("refuseHeldSlot(alias, noHistory) = true, want false")
	}
}

// With no slot file yet, refuseAliasedPaths cannot see that LOCK.0 names
// lock.0 on a case-insensitive volume (both stats fail before the run), so
// the held slot must be refused after lockHost. --prod names a file the diff
// does not change, so that a run without the check stops at its own USAGE
// error (a different stderr message) instead of deadlocking in the history
// append. Mutation: drop the refuseHeldSlot call in runMain and this test
// fails by assertion on a case-insensitive volume.
func TestHeldSlotCaseInsensitiveHistoryIsUsageError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "X")); err != nil {
		t.Skip("temp dir is case-sensitive")
	}
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	t.Setenv("OXRED_LOCK", filepath.Join(dir, "lock"))
	t.Setenv("OXRED_SLOTS", "1")
	t.Setenv("OXRED_LOCK_WAIT", "5s")
	var stderr bytes.Buffer
	code := realMain([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--history", filepath.Join(dir, "LOCK.0"), "--prod", "no-such-file.go"}, &bytes.Buffer{}, &stderr)
	if code != exitCodes["USAGE"] || !strings.Contains(stderr.String(), "same file") {
		t.Errorf("--history LOCK.0 at the held slot: exit %d, stderr %q", code, stderr.String())
	}
}

// Creating the history directory must not rescue a --json path in it: the
// exit code is the one --no-history gives.
func TestHistoryDoesNotChangeSummaryWriteOutcome(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	run := func(extra ...string) int {
		d := filepath.Join(t.TempDir(), "new-dir")
		args := append([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--json", filepath.Join(d, "r.json")}, extra...)
		return realMain(args, &bytes.Buffer{}, &bytes.Buffer{})
	}
	// h in the same absent directory as the summary.
	d := filepath.Join(t.TempDir(), "new-dir")
	withHist := realMain([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--json", filepath.Join(d, "r.json"), "--history", filepath.Join(d, "h.jsonl")}, &bytes.Buffer{}, &bytes.Buffer{})
	if without := run("--no-history"); withHist != without || withHist != exitCodes["ERROR"] {
		t.Errorf("exit with history %d, without %d, want both %d", withHist, without, exitCodes["ERROR"])
	}
}

func TestAppendRepairsPartialTail(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	good := rec("o/a", 1, "x", "RED", "2026-12-01T09:00:00Z")
	if err := appendHistory(h, good); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(h, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"v":1,"ts":"2026-12-01T10:`) // a write cut short
	f.Close()
	if err := appendHistory(h, rec("o/a", 2, "y", "NOT_RED", "2026-12-01T11:00:00Z")); err != nil {
		t.Fatal(err)
	}
	recs, bad, _ := readHistory(h)
	if len(recs) != 2 || bad != 1 || recs[1].PR != 2 {
		t.Fatalf("records=%d bad=%d: the record after a cut-off tail was lost", len(recs), bad)
	}
}

func TestConcurrentAppendsStayWholeLines(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	var wg sync.WaitGroup
	for i := 1; i <= 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := appendHistory(h, rec("o/a", i, "x", "RED", "2026-12-01T09:00:00Z")); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if recs, bad, _ := readHistory(h); len(recs) != 30 || bad != 0 {
		t.Fatalf("records=%d bad=%d", len(recs), bad)
	}
}

// Order is by instant, not by string: offsets and fractions both count.
func TestStatsOrdersByInstant(t *testing.T) {
	recs := []histRecord{
		// 10:30+05:00 is 05:30Z, before 08:00Z although "10:30" > "08:00" as text.
		rec("o/a", 1, "h1", "PARTIAL", "2026-12-01T10:30:00+05:00"),
		rec("o/a", 1, "h2", "RED", "2026-12-01T08:00:00Z"),
		// Same second, told apart by the fraction: RED came first, so no transition.
		rec("o/a", 2, "h3", "RED", "2026-12-01T08:00:00.100Z"),
		rec("o/a", 2, "h4", "NOT_RED", "2026-12-01T08:00:00.900Z"),
	}
	if s := computeStats(recs, time.Time{}, "", ""); s.PRs.FlaggedThenRed != 1 {
		t.Errorf("flagged_then_red = %d, want 1 (PR 1 only)", s.PRs.FlaggedThenRed)
	}
}

func TestReadHistoryCountsBadTimestamp(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	os.WriteFile(h, []byte(`{"v":1,"ts":"yesterday","repo":"o/a","verdict":"RED"}`+"\n"+`{"v":1,"ts":"2026-12-01T09:00:00Z","repo":"o/a","verdict":"RED"}`+"\n"), 0o600)
	if recs, bad, _ := readHistory(h); len(recs) != 1 || bad != 1 {
		t.Fatalf("records=%d bad=%d", len(recs), bad)
	}
}

// Observations and dispatches leave room for the first run at the same head.
func TestHistoryImportDedupesOnlyRuns(t *testing.T) {
	dir, h := t.TempDir(), filepath.Join(t.TempDir(), "h.jsonl")
	writeSummary(t, dir, "my-repo-12.json", "NOT_RED", "aaa", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	obs := rec("my-repo", 12, "aaa", "NOT_RED", "2026-12-01T08:00:00Z")
	obs.Source, obs.PRState = sourceObserved, prOpen
	if err := appendHistory(h, obs); err != nil {
		t.Fatal(err)
	}
	attempt := rec("my-repo", 12, "aaa", "", "2026-12-01T08:30:00Z")
	attempt.Source, attempt.Trigger = sourceAttempt, triggerRecheck
	if err := appendHistory(h, attempt); err != nil {
		t.Fatal(err)
	}
	if added, _, dup, err := importSummaries(dir, h, ""); err != nil || added != 1 || dup != 0 {
		t.Errorf("added=%d dup=%d err=%v, want the summary imported", added, dup, err)
	}
}

func TestPRRepoFromURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/Acme/Widget/pull/5":   "acme/widget",
		"https://ghe.example.invalid/o/n/pull/12": "o/n",
		"": "",
		"https://github.com/acme/widget/issues/5": "",
		"https://github.com/acme/widget/pull":     "",
	} {
		if got := prRepoFromURL(in); got != want {
			t.Errorf("prRepoFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// --pr resolves against whatever repo gh picks (an upstream, not the fork the
// checkout's origin names); the history records the PR under that repo.
func TestPRRunIsRecordedUnderTheRepoGhResolved(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = api ]; then echo '{\"ref\":\"refs/heads/main\",\"object\":{\"sha\":\"b1\"}}'; exit 0; fi\n" +
		"echo '{\"baseRefName\":\"main\",\"baseRefOid\":\"b1\",\"headRefOid\":\"h1\",\"url\":\"https://github.com/upstream/widget/pull/7\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	o := &options{pr: 7, repo: t.TempDir()}
	if base, head, err := resolveRefs(context.Background(), o); err != nil || base != "b1" || head != "h1" {
		t.Fatalf("resolveRefs = %q %q %v", base, head, err)
	}
	h := filepath.Join(t.TempDir(), "h.jsonl")
	recordRun(io.Discard, h, o, &report{Tool: "oxred", Verdict: "RED", ExitCode: exitCodes["RED"], Head: "h1"})
	recs, _, _ := readHistory(h)
	if len(recs) != 1 || recs[0].Repo != "upstream/widget" || recs[0].PR != 7 {
		t.Errorf("records = %+v, want the PR under upstream/widget", recs)
	}
}
