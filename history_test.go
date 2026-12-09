// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
		"HOLDOUT_FAILS": true, "REGRESSION": true, "FLAGGED": true}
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
	s := computeStats(recs, time.Time{}, "")
	if s.Runs != 7 || s.Flagged != 3 {
		t.Errorf("runs=%d flagged=%d", s.Runs, s.Flagged)
	}
	if s.PRs != (prStats{Distinct: 3, Rerun: 2, EverFlagged: 3, FlaggedThenRed: 1}) {
		t.Errorf("prs = %+v", s.PRs)
	}
	if s.ByWeek["2026-W49"].Runs != 4 || s.ByWeek["2026-W50"].Runs != 3 {
		t.Errorf("weeks = %+v", s.ByWeek)
	}
	if got := computeStats(recs, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), "b"); got.Runs != 3 || got.ByRepo["o/b"].Flagged != 1 {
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
	added, skipped, dup, err := importSummaries(dir, h)
	if err != nil || added != 3 || skipped != 1 || dup != 0 {
		t.Fatalf("first import: added=%d skipped=%d dup=%d err=%v", added, skipped, dup, err)
	}
	added, _, dup, err = importSummaries(dir, h)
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
