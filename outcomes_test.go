// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// mk is rec with the outcome-era fields.
func mk(repo string, pr int, head, verdict, ts, agent string, args ...string) histRecord {
	h := rec(repo, pr, head, verdict, ts)
	h.Agent, h.Args = agent, args
	if len(args) > 0 {
		h.RepoDir = "/work/" + repo
	}
	return h
}

func outcomeRec(repo string, pr int, head, verdict, ts, state string) histRecord {
	h := rec(repo, pr, head, verdict, ts)
	h.Source, h.PRState, h.PRClosedAt = sourceOutcome, state, ts
	return h
}

func observationRec(repo string, pr int, head, verdict, ts, state string) histRecord {
	h := rec(repo, pr, head, verdict, ts)
	h.Source, h.PRState = sourceObserved, state
	return h
}

func TestAttemptNumbersIgnoreSameHeadReruns(t *testing.T) {
	var runs []timedRec
	for _, head := range []string{"h1", "h1", "h2", "h1", "h3", "h3"} {
		runs = append(runs, timedRec{histRecord: rec("o/a", 1, head, "NOT_RED", "2026-12-01T10:00:00Z")})
	}
	if got, want := attemptNumbers(runs), []int{1, 1, 2, 1, 3, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("attempt numbers = %v, want %v", got, want)
	}
}

func TestOutcomeRowsOnFixtureHistory(t *testing.T) {
	args := []string{"--pr", "1"}
	recs := []histRecord{
		// fixed, with several runs on the way: still one fixed PR
		mk("o/a", 1, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		mk("o/a", 1, "h1", "NOT_RED", "2026-12-01T10:05:00Z", "", args...),
		mk("o/a", 1, "h2", "RED", "2026-12-01T12:00:00Z", "", args...),
		mk("o/a", 1, "h2", "RED", "2026-12-01T12:30:00Z", "", args...),
		mk("o/a", 1, "h3", "RED", "2026-12-01T13:00:00Z", "", args...),
		// fixed 4 h after its flag: the median of 2 h and 4 h is 3 h
		mk("o/a", 8, "k1", "PARTIAL", "2026-12-02T10:00:00Z", "", args...),
		mk("o/a", 8, "k2", "RED", "2026-12-02T14:00:00Z", "", args...),
		// still flagged after a fix push
		mk("o/a", 2, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		mk("o/a", 2, "h2", "BUILD_ONLY", "2026-12-01T11:00:00Z", "", args...),
		// merged and closed with the flag standing
		mk("o/a", 3, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		outcomeRec("o/a", 3, "h1", "NOT_RED", "2026-12-01T18:00:00Z", prMerged),
		mk("o/a", 4, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		outcomeRec("o/a", 4, "h1", "NOT_RED", "2026-12-01T18:00:00Z", prClosed),
		// open: flagged with args stored and observed open on GitHub; not followed: no args
		mk("o/a", 5, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		observationRec("o/a", 5, "h1", "NOT_RED", "2026-12-01T20:00:00Z", prOpen),
		mk("o/a", 6, "h1", "NOT_RED", "2026-12-01T10:00:00Z", ""),
		// A flagged then ERROR on B: B produced no finding, so no fix push and not "still flagged"
		mk("o/a", 9, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		mk("o/a", 9, "h2", "ERROR", "2026-12-01T11:00:00Z", "", args...),
		// A flagged, B flagged, B again clean (a flaky repeat): not a fix push
		mk("o/a", 10, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		mk("o/a", 10, "h2", "NOT_RED", "2026-12-01T11:00:00Z", "", args...),
		mk("o/a", 10, "h2", "RED", "2026-12-01T11:30:00Z", "", args...),
		// never flagged: in no outcome row
		mk("o/a", 7, "h1", "RED", "2026-12-01T10:00:00Z", "", args...),
	}
	s := computeStats(recs, time.Time{}, "", "")
	want := outcomeStats{Fixed: 2, StillFlagged: 2, Merged: 1, Closed: 1, Open: 1, NotFollowed: 2}
	got := s.Outcomes
	med := got.MedianFixSeconds
	got.MedianFixSeconds = nil
	if got != want {
		t.Errorf("outcomes = %+v, want %+v", got, want)
	}
	if med == nil || *med != 3*3600 {
		t.Errorf("median fix seconds = %v, want 10800", med)
	}
	if s.Runs != 19 || s.PRs.Distinct != 10 {
		// the two outcome records are not runs
		t.Errorf("runs=%d prs=%d, want 19 runs over 10 PRs", s.Runs, s.PRs.Distinct)
	}
	if s.ByWeek["2026-W49"].Fixed != 2 {
		t.Errorf("by_week fixed = %+v", s.ByWeek)
	}
}

func TestAttemptBucketsPerAgent(t *testing.T) {
	a := []string{"--pr", "1"}
	recs := []histRecord{
		// devin: clean on attempt 1
		mk("o/a", 1, "h1", "RED", "2026-12-01T10:00:00Z", "devin", a...),
		// devin: flagged twice on the same head, clean on attempt 2
		mk("o/a", 2, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "devin", a...),
		mk("o/a", 2, "h1", "NOT_RED", "2026-12-01T10:10:00Z", "devin", a...),
		mk("o/a", 2, "h2", "RED", "2026-12-01T11:00:00Z", "devin", a...),
		// opus: clean on attempt 4; and one never clean
		mk("o/a", 3, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "opus", a...),
		mk("o/a", 3, "h2", "NOT_RED", "2026-12-01T11:00:00Z", "opus", a...),
		mk("o/a", 3, "h3", "NOT_RED", "2026-12-01T12:00:00Z", "opus", a...),
		mk("o/a", 3, "h4", "RED", "2026-12-01T13:00:00Z", "opus", a...),
		mk("o/a", 4, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "opus", a...),
		// no agent: clean on attempt 3; an ERROR run is not a clean bill
		mk("o/a", 5, "h1", "ERROR", "2026-12-01T10:00:00Z", ""),
		mk("o/a", 5, "h2", "NOT_RED", "2026-12-01T11:00:00Z", ""),
		mk("o/a", 5, "h3", "RED", "2026-12-01T12:00:00Z", ""),
	}
	s := computeStats(recs, time.Time{}, "", "")
	wantAll := attemptStats{PRs: 5, Clean1: 1, Clean2: 1, Clean3: 1, Clean4Plus: 1, Never: 1, MeanAttempts: (1.0 + 2 + 4 + 3) / 4}
	if s.Attempts != wantAll {
		t.Errorf("attempts = %+v, want %+v", s.Attempts, wantAll)
	}
	want := map[string]attemptStats{
		"devin":   {PRs: 2, Clean1: 1, Clean2: 1, MeanAttempts: 1.5},
		"opus":    {PRs: 2, Clean4Plus: 1, Never: 1, MeanAttempts: 4},
		agentNone: {PRs: 1, Clean3: 1, MeanAttempts: 3},
	}
	if !reflect.DeepEqual(s.ByAgent, want) {
		t.Errorf("by_agent = %+v, want %+v", s.ByAgent, want)
	}
	var out bytes.Buffer
	writeStats(&out, s)
	for _, w := range []string{"AGENT", "devin", "CLEAN #3+", "ATTEMPTS TO COME CLEAN", "OUTCOMES OF FLAGGED PRS"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("human output lacks %q:\n%s", w, out.String())
		}
	}
}

func TestStatsAgentFilter(t *testing.T) {
	recs := []histRecord{
		mk("o/a", 1, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "devin"),
		mk("o/a", 2, "h1", "RED", "2026-12-01T10:00:00Z", "Qwen4"),
		mk("o/a", 3, "h1", "NOT_RED", "2026-12-01T10:00:00Z", ""),
	}
	for filter, want := range map[string]int{"DEVIN": 1, "qwen4": 1, agentNone: 1, "nobody": 0, "": 3} {
		s := computeStatsOpts(recs, statsOpts{Agent: filter})
		if s.Runs != want || s.PRs.Distinct != want {
			t.Errorf("--agent %q: runs=%d prs=%d, want %d", filter, s.Runs, s.PRs.Distinct, want)
		}
	}
}

func TestTrendIsEightCalendarWeeksZeroFilled(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC) // 2026-W50
	recs := []histRecord{
		mk("o/a", 1, "h1", "NOT_RED", "2026-10-06T10:00:00Z", ""), // W41: outside the window
		mk("o/a", 2, "h1", "NOT_RED", "2026-11-17T10:00:00Z", ""), // W47
		mk("o/a", 2, "h2", "RED", "2026-11-18T10:00:00Z", ""),     // W47, the fix
	}
	s := computeStatsOpts(recs, statsOpts{Now: now})
	if len(s.Trend) != trendWeeks || s.Trend[0].Week != "2026-W43" || s.Trend[trendWeeks-1].Week != "2026-W50" {
		t.Fatalf("trend = %+v", s.Trend)
	}
	for _, w := range s.Trend {
		want := repoStat{}
		if w.Week == "2026-W47" {
			want = repoStat{Runs: 2, Flagged: 1, Fixed: 1}
		}
		if w.repoStat != want {
			t.Errorf("%s = %+v, want %+v", w.Week, w.repoStat, want)
		}
	}
	since := computeStatsOpts(recs, statsOpts{Now: now, Since: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)})
	if len(since.Trend) != 2 || since.Trend[0].Week != "2026-W49" {
		t.Errorf("--since trend = %+v", since.Trend)
	}
	var out bytes.Buffer
	writeStats(&out, s)
	if !strings.Contains(out.String(), "2026-W46 0/0/0  2026-W47 2/1/1") {
		t.Errorf("trend line:\n%s", out.String())
	}
}

func TestPRTimelineOrderAttemptAndAgent(t *testing.T) {
	a := []string{"--pr", "9"}
	r2 := mk("o/a", 9, "bbbbbbbbbbbb", "RED", "2026-12-01T12:00:00Z", "devin", a...)
	r2.Trigger, r2.PrevHead = triggerRecheck, "aaaaaaaaaaaa"
	r1 := mk("o/a", 9, "aaaaaaaaaaaa", "NOT_RED", "2026-12-01T10:00:00Z", "devin", a...)
	r1.TestsByVerdict = map[string]int{"NOT_RED": 2, "RED": 1}
	r1b := mk("o/a", 9, "aaaaaaaaaaaa", "NOT_RED", "2026-12-01T10:30:00Z", "devin", a...)
	// file order is not time order: the timeline sorts
	recs := []histRecord{r2, outcomeRec("o/a", 9, "bbbbbbbbbbbb", "RED", "2026-12-02T09:00:00Z", prMerged), r1b, r1, mk("o/a", 10, "x", "RED", "2026-12-01T10:00:00Z", "")}
	tl := prTimeline(recs, statsOpts{}, "O/A", 9)
	var order []string
	for _, l := range tl.Timeline {
		order = append(order, fmt.Sprintf("%s:%s:%d:%s", l.Kind, l.Head[:1], l.Attempt, l.Agent))
	}
	want := []string{"run:a:1:devin", "run:a:1:devin", "run:b:2:devin", "outcome:b:0:" + agentNone}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("timeline = %v, want %v", order, want)
	}
	if tl.Outcome != outFixed {
		t.Errorf("outcome = %q", tl.Outcome)
	}
	var out bytes.Buffer
	writeTimeline(&out, tl)
	for _, w := range []string{"attempt 2  agent devin  head bbbbbbb  recheck  RED", "head aaaaaaa  manual  NOT_RED  tests: NOT_RED=2 RED=1", "outcome: merged", "outcome: fixed"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("timeline output lacks %q:\n%s", w, out.String())
		}
	}
	if got := prTimeline(recs, statsOpts{}, "o/a", 77); got.Outcome != outNotFlagged || len(got.Timeline) != 0 {
		t.Errorf("unknown PR: %+v", got)
	}
}

func TestStatsMainPRFlag(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	if err := appendHistory(h, mk("o/a", 9, "aaaaaaaa", "NOT_RED", "2026-12-01T10:00:00Z", "devin")); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := statsMain([]string{"--history", h, "--pr", "o/a#9"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "attempt 1  agent devin") {
		t.Errorf("code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if code := statsMain([]string{"--history", h, "--pr", "nonsense"}, &out, &errb); code != exitCodes["USAGE"] {
		t.Errorf("bad --pr: code %d", code)
	}
	out.Reset()
	if code := statsMain([]string{"--history", h, "--agent", "devin", "--json"}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"by_agent"`) || !strings.Contains(out.String(), `"agent": "devin"`) {
		t.Errorf("code=%d json=%s", code, out.String())
	}
}

// Every registered run flag has an explicit replay classification, because
// its value is stored in the history's args. A new flag fails here until its
// author decides how the value is stored and replayed; a stale entry fails too.
func TestEveryRunFlagHasAReplayClass(t *testing.T) {
	var o options
	var fv runFlagVals
	fs := newRunFlagSet(&o, &fv, io.Discard)
	seen := map[string]bool{}
	n := 0
	fs.VisitAll(func(f *flag.Flag) {
		n++
		seen[f.Name] = true
		if runFlagClass[f.Name] == 0 {
			t.Errorf("run flag --%s has no replay classification in runFlagClass: decide whether its value may be stored in the history", f.Name)
		}
	})
	if n != len(runFlagClass) {
		t.Errorf("%d run flags registered, %d classified", n, len(runFlagClass))
	}
	// the classes themselves are the contract of the stored argv
	for name, want := range map[string]argClass{
		"repo": argReplaced, "history": argReplaced, "pr": argReplaced, "holdout": argPath, "link": argLink,
		"python": argVerbatim, "agent": argVerbatim, "prod": argVerbatim,
	} {
		if fs.Lookup(name) == nil {
			t.Errorf("--%s is not a run flag", name)
		}
		if got := runFlagClass[name]; got != want {
			t.Errorf("runFlagClass[%q] = %d, want %d", name, got, want)
		}
	}
	for name := range runFlagClass {
		if !seen[name] {
			t.Errorf("runFlagClass lists --%s, which is not a run flag", name)
		}
	}
}

func TestRerunArgsRebuildsFromParsedFlags(t *testing.T) {
	stored := []string{"--repo", "rel/checkout", "--pr", "5", "--holdout", "held", "--link=node_modules=deps", "--link", "bare",
		"--python", ".venv/bin/python", "--agent", "devin", "--no-p2p", "--json", "old.json", "--history=old.jsonl", "--publish", "old.json", "--no-history", "--", "stray"}
	got := rerunArgs(stored, "/orch/cwd", "/abs/checkout", "/h.jsonl", "base1", "head2")
	want := []string{"--holdout=/orch/cwd/held", "--link=node_modules=/orch/cwd/deps", "--link=bare", "--python=.venv/bin/python",
		"--agent=devin", "--no-p2p",
		"--repo=/abs/checkout", "--history=/h.jsonl", "--no-history=false", "--json=", "--base=base1", "--head=head2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rerunArgs =\n %v\nwant\n %v", got, want)
	}
	// stored argv forms: single dash, an explicit bool value, a value that
	// starts with a dash, a relative interpreter (stays clone-relative), an
	// unknown token (kept verbatim) and the -- cut
	got2 := rerunArgs([]string{"-prod", "src", "--no-coverage=false", "--vitest-arg", "--run", "--python=.venv/bin/python", "--bogus", "--", "--agent", "x"},
		"/orch", "/co", "/h", "b", "h")
	want2 := []string{"--prod=src", "--no-coverage=false", "--vitest-arg=--run", "--python=.venv/bin/python", "--bogus",
		"--repo=/co", "--history=/h", "--no-history=false", "--json=", "--base=b", "--head=h"}
	if !reflect.DeepEqual(got2, want2) {
		t.Errorf("rerunArgs forms =\n %v\nwant\n %v", got2, want2)
	}
	// resolveArg per class
	for _, c := range []struct {
		class       argClass
		in, wantOut string
	}{
		{argPath, "held", "/orch/held"}, {argPath, "/abs/held", "/abs/held"}, {argLink, "nm=src", "nm=/orch/src"},
		{argLink, "nm", "nm"}, {argVerbatim, "rel/path", "rel/path"},
	} {
		if g := resolveArg(c.class, "/orch", c.in); g != c.wantOut {
			t.Errorf("resolveArg(%d, %q) = %q, want %q", c.class, c.in, g, c.wantOut)
		}
	}
	// the rebuilt argv must parse: overrides sit before any terminator
	var o options
	var fv runFlagVals
	fs := newRunFlagSet(&o, &fv, io.Discard)
	if err := fs.Parse(got); err != nil || fs.NArg() != 0 || o.base != "base1" || o.head != "head2" || o.pr != 0 || fv.noHistory {
		t.Errorf("parse: err=%v narg=%d base=%q head=%q pr=%d noHistory=%v", err, fs.NArg(), o.base, o.head, o.pr, fv.noHistory)
	}
}

// The args, repo_dir, agent and trigger of a run reach its history record.
func TestRunRecordsArgsAgentAndRecheckMeta(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	h := filepath.Join(t.TempDir(), "h.jsonl")
	args := []string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--history", h, "--agent", "devin", "--no-coverage", "--no-line-mutants", "--json", filepath.Join(t.TempDir(), "r.json")}
	var stderr bytes.Buffer
	runMain(args, &bytes.Buffer{}, &stderr, runMeta{})
	runMain(args, &bytes.Buffer{}, &stderr, runMeta{trigger: triggerRecheck, prevHead: "oldhead"})
	recs, _, err := readHistory(h)
	if err != nil || len(recs) != 2 {
		t.Fatalf("records=%d err=%v stderr=%s", len(recs), err, stderr.String())
	}
	if r := recs[0]; r.Trigger != triggerManual || r.PrevHead != "" || r.Agent != "devin" || !reflect.DeepEqual(r.Args, args) || !samePath(r.RepoDir, f.dir) || r.Cwd == "" {
		t.Errorf("manual record = %+v", r)
	}
	if r := recs[1]; r.Trigger != triggerRecheck || r.PrevHead != "oldhead" || r.Agent != "devin" {
		t.Errorf("recheck record = %+v", r)
	}
	if _, err := os.Stat(h); err != nil {
		t.Fatal(err)
	}
}

// A clean repeat on the flagged head must not erase the unresolved finding: the
// fix is the clean run on the next head.
func TestSameHeadCleanRerunKeepsTheFlaggedHead(t *testing.T) {
	args := []string{"--pr", "1"}
	recs := []histRecord{
		mk("o/a", 1, "A", "NOT_RED", "2026-12-01T10:00:00Z", "", args...),
		mk("o/a", 1, "A", "RED", "2026-12-01T10:30:00Z", "", args...),
		mk("o/a", 1, "B", "RED", "2026-12-01T12:00:00Z", "", args...),
	}
	s := computeStats(recs, time.Time{}, "", "")
	if s.Outcomes.Fixed != 1 || s.Outcomes.NotFollowed != 0 || s.Outcomes.MedianFixSeconds == nil || *s.Outcomes.MedianFixSeconds != 2*3600 {
		t.Errorf("flagged A, clean A, clean B must be fixed at B (2 h after the flag): %+v", s.Outcomes)
	}
	// a clean repeat alone is still not a fix
	s = computeStats(recs[:2], time.Time{}, "", "")
	if s.Outcomes.Fixed != 0 {
		t.Errorf("a clean repeat on the flagged head is not a fix: %+v", s.Outcomes)
	}
}

// An observation of a head no conclusive run judged is "new head, rerun
// pending", whatever the PR state says: the state belongs to an unchecked head.
func TestUncheckedNewHeadIsPendingNotAnOutcome(t *testing.T) {
	args := []string{"--pr", "1"}
	flagged := mk("o/a", 1, "h1", "NOT_RED", "2026-12-01T10:00:00Z", "", args...)
	for _, c := range []struct {
		name string
		recs []histRecord
		want string
	}{
		{"open on the same head", []histRecord{flagged, observationRec("o/a", 1, "h1", "NOT_RED", "2026-12-01T11:00:00Z", prOpen)}, outOpen},
		{"open on a new head", []histRecord{flagged, observationRec("o/a", 1, "h2", "NOT_RED", "2026-12-01T11:00:00Z", prOpen)}, outPending},
		{"merged on a new head", []histRecord{flagged, observationRec("o/a", 1, "h2", "NOT_RED", "2026-12-01T11:00:00Z", prMerged)}, outPending},
		{"merged on a new head that was re-run and still flags", []histRecord{flagged,
			mk("o/a", 1, "h2", "NOT_RED", "2026-12-01T11:30:00Z", "", args...),
			observationRec("o/a", 1, "h2", "NOT_RED", "2026-12-01T11:00:00Z", prMerged)}, outMerged},
		{"observed before a later manual run on another head", []histRecord{flagged,
			observationRec("o/a", 1, "h1", "NOT_RED", "2026-12-01T10:30:00Z", prOpen),
			mk("o/a", 1, "h3", "NOT_RED", "2026-12-01T11:00:00Z", "", args...)}, outStillFlagged},
	} {
		g := groupPRs(filterRecords(c.recs, statsOpts{}))[prKey{"o/a", 1}]
		if got := classifyOutcome(g); got != c.want {
			t.Errorf("%s: outcome = %q, want %q", c.name, got, c.want)
		}
	}
	if s := computeStats([]histRecord{flagged, observationRec("o/a", 1, "h2", "NOT_RED", "2026-12-01T11:00:00Z", prOpen)}, time.Time{}, "", ""); s.Outcomes.Pending != 1 || s.Outcomes.Open != 0 {
		t.Errorf("stats outcomes = %+v", s.Outcomes)
	}
}
