// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeGH answers `gh pr view N -R repo --json ...` from a table and records
// the calls; nothing here touches the network.
type fakeGH struct {
	prs   map[string]string // "owner/name#N" -> JSON
	calls []string
}

func (f *fakeGH) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if len(args) == 1 && args[0] == "--version" {
		return []byte("gh version fake"), nil
	}
	if len(args) >= 5 && args[0] == "pr" && args[1] == "view" && args[3] == "-R" {
		if j, ok := f.prs[args[4]+"#"+args[2]]; ok {
			return []byte(j), nil
		}
	}
	return nil, fmt.Errorf("fake gh: no PR for %v", args)
}

func (f *fakeGH) views() int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "pr view") {
			n++
		}
	}
	return n
}

type fakeRerun struct {
	args  [][]string
	metas []runMeta
	code  *int   // when set, the exit code returned instead of RED (a variant replay)
	hist  string // when set, run appends its own recheck run row to this history first
}

func (f *fakeRerun) run(args []string, meta runMeta) int {
	f.args, f.metas = append(f.args, args), append(f.metas, meta)
	code := exitCodes["RED"]
	if f.code != nil {
		code = *f.code
	}
	if f.hist != "" {
		head := meta.prevHead
		for _, a := range args {
			if strings.HasPrefix(a, "--head=") {
				head = strings.TrimPrefix(a, "--head=")
			}
		}
		row := flaggedWithArgs(meta.repo, meta.pr, head)
		row.Trigger, row.ExitCode = triggerRecheck, code
		for v, c := range exitCodes {
			if c == code {
				row.Verdict = v
			}
		}
		row.TS = recheckNow.Format(time.RFC3339Nano)
		_ = appendHistory(f.hist, row)
	}
	return code
}

func ghJSON(state, head, merged, closed string) string {
	return fmt.Sprintf(`{"state":%q,"headRefOid":%q,"baseRefOid":"base1","mergedAt":%q,"closedAt":%q,"title":"feat: a PR title"}`, state, head, merged, closed)
}

var recheckNow = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

// fakeRepoOf: the checkout /work/<owner>/<name> belongs to <owner>/<name>.
func fakeRepoOf(_ context.Context, dir string) string { return strings.TrimPrefix(dir, "/work/") }

func recheckHistory(t *testing.T, recs ...histRecord) string {
	t.Helper()
	h := filepath.Join(t.TempDir(), "h.jsonl")
	for _, r := range recs {
		if err := appendHistory(h, r); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func recheckEnvOf(gh *fakeGH, rr *fakeRerun) recheckEnv {
	return recheckEnv{gh: gh.run, rerun: rr.run, repoOf: fakeRepoOf, now: func() time.Time { return recheckNow }}
}

func recheck(t *testing.T, gh *fakeGH, rr *fakeRerun, h string, extra ...string) (int, string, recheckOut) {
	t.Helper()
	var out, errb bytes.Buffer
	code := recheckRun(append([]string{"--history", h, "--json"}, extra...), &out, &errb, recheckEnvOf(gh, rr))
	var res recheckOut
	if code == 0 {
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("recheck JSON: %v\n%s", err, out.String())
		}
	}
	return code, errb.String(), res
}

func flaggedWithArgs(repo string, pr int, head string) histRecord {
	r := mk(repo, pr, head, "NOT_RED", "2026-12-01T10:00:00Z", "devin", "--repo", "/work/x", "--pr", fmt.Sprint(pr))
	r.Cwd = "/orch"
	return r
}

func stateRecs(t *testing.T, h string) []histRecord {
	t.Helper()
	recs, _, _ := readHistory(h)
	var out []histRecord
	for _, r := range recs {
		if recordKind(r) == recState {
			out = append(out, r)
		}
	}
	return out
}

func TestRecheckHeadChangedRerunsUnderThePlannedIdentity(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	code, _, res := recheck(t, gh, rr, h)
	if code != 0 || len(rr.args) != 1 || len(res.Items) != 1 || res.Items[0].Action != "rerun" || !res.Items[0].Done {
		t.Fatalf("code=%d reruns=%d items=%+v", code, len(rr.args), res.Items)
	}
	if want := (runMeta{trigger: triggerRecheck, prevHead: "old1", repo: "acme/widget", pr: 5}); rr.metas[0] != want {
		t.Errorf("meta = %+v, want %+v", rr.metas[0], want)
	}
	got := rr.args[0]
	// the policy stage's title rules need the title, which the pinned re-run
	// cannot look up itself
	for _, w := range []string{"--base=base1", "--head=new2", "--repo=/work/acme/widget", "--title=feat: a PR title"} {
		if !contains(got, w) {
			t.Errorf("args lack %s: %v", w, got)
		}
	}
	for _, a := range got {
		if a == "--pr" || strings.HasPrefix(a, "--pr=") {
			t.Errorf("the re-run must not look the PR up again: %v", got)
		}
	}
	if n := gh.views(); n != 1 {
		t.Errorf("gh pr view calls = %d, want 1 (resolved once, in recheck)", n)
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// The whole path with the real run: the re-run lands in the same PR timeline
// as the run it follows, under the planned repo (the fixture's origin is not
// acme/widget), pinned to the base and head recheck resolved.
func TestRecheckRealReplayLandsInTheSamePRTimeline(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	head1 := gitT(t, f.dir, "rev-parse", "HEAD")
	gitT(t, f.dir, "commit", "-q", "--allow-empty", "-m", "fix push")
	head2 := gitT(t, f.dir, "rev-parse", "HEAD")
	h := filepath.Join(t.TempDir(), "h.jsonl")
	first := mk("acme/widget", 5, head1, "NO_TESTS", "2026-12-01T10:00:00Z", "devin",
		"--repo", f.dir, "--pr", "5", "--agent", "devin", "--no-coverage", "--no-line-mutants")
	first.RepoDir, first.Cwd = f.dir, t.TempDir()
	if err := appendHistory(h, first); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": fmt.Sprintf(`{"state":"OPEN","headRefOid":%q,"baseRefOid":%q,"mergedAt":"","closedAt":""}`, head2, f.base)}}
	env := recheckEnv{gh: gh.run, now: func() time.Time { return recheckNow },
		repoOf: func(context.Context, string) string { return "acme/widget" },
		rerun:  func(args []string, meta runMeta) int { return runMain(args, io.Discard, &stderr, meta) }}
	if code := recheckRun([]string{"--history", h}, io.Discard, &stderr, env); code != 0 {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	recs, _, _ := readHistory(h)
	var runs []histRecord
	for _, r := range recs {
		if recordKind(r) == recRun {
			runs = append(runs, r)
		}
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, stderr: %s", len(runs), stderr.String())
	}
	r := runs[1]
	if r.Trigger != triggerRecheck || r.PrevHead != head1 || r.Head != head2 || r.Agent != "devin" || r.Repo != "acme/widget" || r.PR != 5 {
		t.Errorf("re-run record = %+v", r)
	}
	tl := prTimeline(recs, statsOpts{}, "acme/widget", 5)
	var attempts []int
	for _, l := range tl.Timeline {
		if l.Kind == "run" {
			attempts = append(attempts, l.Attempt)
		}
	}
	if !reflect.DeepEqual(attempts, []int{1, 2}) {
		t.Errorf("timeline attempts = %v, want [1 2]", attempts)
	}
}

func TestRecheckErrorRowDoesNotFreezeFollowUp(t *testing.T) {
	failed := mk("acme/widget", 5, "new2", "ERROR", "2026-12-02T10:00:00Z", "devin", "--pr", "5")
	failed.RepoDir = "/work/acme/widget"
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"), failed)
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h)
	if len(res.Items) != 1 || res.Items[0].Action != "rerun" || len(rr.args) != 1 {
		t.Fatalf("a PR whose latest run is ERROR must be retried: items=%+v reruns=%d", res.Items, len(rr.args))
	}
	if res.Items[0].Head != "old1" {
		t.Errorf("follow-up must start from the last conclusive run, got head %q", res.Items[0].Head)
	}
}

func TestRecheckUnchangedOpenRecordsOneObservation(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "old1", "", "")}}
	rr := &fakeRerun{}
	var res recheckOut
	for i := 0; i < 2; i++ {
		_, _, res = recheck(t, gh, rr, h)
	}
	if len(rr.args) != 0 || len(res.Items) != 1 || res.Items[0].Action != "skip" || !strings.Contains(res.Items[0].Reason, "waiting for a fix push") {
		t.Errorf("reruns=%d items=%+v", len(rr.args), res.Items)
	}
	obs := stateRecs(t, h)
	if len(obs) != 1 || obs[0].Source != sourceObserved || obs[0].PRState != prOpen || obs[0].Head != "old1" {
		t.Fatalf("observations = %+v, want one open observation (the repeat lookup writes nothing)", obs)
	}
	recs, _, _ := readHistory(h)
	if s := computeStats(recs, time.Time{}, "", ""); s.Outcomes.Open != 1 || s.Outcomes.NotFollowed != 0 || s.Runs != 1 {
		t.Errorf("stats after observation: %+v runs=%d", s.Outcomes, s.Runs)
	}
	// before any observation the same PR is "not followed"
	if s := computeStats(recs[:1], time.Time{}, "", ""); s.Outcomes.Open != 0 || s.Outcomes.NotFollowed != 1 {
		t.Errorf("stats before observation: %+v", s.Outcomes)
	}
}

func TestRecheckMergedWritesOneOutcomeOnce(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("MERGED", "old1", "2026-12-02T09:00:00Z", "2026-12-02T09:00:00Z")}}
	rr := &fakeRerun{}
	for i := 0; i < 2; i++ {
		if code, errs, _ := recheck(t, gh, rr, h); code != 0 {
			t.Fatalf("call %d: code %d %s", i, code, errs)
		}
	}
	outcomes := stateRecs(t, h)
	if len(outcomes) != 1 || len(rr.args) != 0 {
		t.Fatalf("outcomes=%d reruns=%d", len(outcomes), len(rr.args))
	}
	if o := outcomes[0]; o.Source != sourceOutcome || o.PRState != prMerged || o.PRClosedAt != "2026-12-02T09:00:00Z" || o.Verdict != "NOT_RED" || o.Head != "old1" || o.Agent != "devin" || o.TS != recheckNow.Format(time.RFC3339Nano) {
		t.Errorf("outcome = %+v", o)
	}
	recs, _, _ := readHistory(h)
	if s := computeStats(recs, time.Time{}, "", ""); s.Outcomes.Merged != 1 || s.Runs != 1 {
		t.Errorf("stats: merged=%d runs=%d", s.Outcomes.Merged, s.Runs)
	}
}

// A recorded closure does not end follow-up: the PR is looked up again, a
// reopening is recorded, and a later push re-runs.
func TestRecheckClosedPRIsLookedUpAgain(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("CLOSED", "old1", "", "2026-12-03T09:00:00Z")}}
	rr := &fakeRerun{}
	recheck(t, gh, rr, h)
	if o := stateRecs(t, h); len(o) != 1 || o[0].PRState != prClosed || o[0].PRClosedAt != "2026-12-03T09:00:00Z" {
		t.Fatalf("closed outcome = %+v", o)
	}
	gh.prs["acme/widget#5"] = ghJSON("OPEN", "old1", "", "")
	recheck(t, gh, rr, h)
	st := stateRecs(t, h)
	if gh.views() != 2 || len(st) != 2 || st[1].PRState != prOpen {
		t.Fatalf("reopened PR: views=%d states=%+v", gh.views(), st)
	}
	recs, _, _ := readHistory(h)
	if s := computeStats(recs, time.Time{}, "", ""); s.Outcomes.Closed != 0 || s.Outcomes.Open != 1 {
		t.Errorf("a reopened PR must read open: %+v", s.Outcomes)
	}
	gh.prs["acme/widget#5"] = ghJSON("OPEN", "new2", "", "")
	recheck(t, gh, rr, h)
	if len(rr.args) != 1 {
		t.Errorf("a push after the closure must re-run, reruns=%d", len(rr.args))
	}
}

func TestRecheckSkipsRecordsWithoutArgs(t *testing.T) {
	old := rec("acme/widget", 5, "old1", "NOT_RED", "2026-12-01T10:00:00Z") // written before args existed
	h := recheckHistory(t, old)
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h)
	if len(rr.args) != 0 || gh.views() != 0 || len(res.Items) != 1 || res.Items[0].Action != "skip" || !strings.Contains(res.Items[0].Reason, "no args stored") {
		t.Errorf("reruns=%d views=%d items=%+v", len(rr.args), gh.views(), res.Items)
	}
}

func TestRecheckSkipsACheckoutOfAnotherRepo(t *testing.T) {
	r := flaggedWithArgs("acme/widget", 5, "old1")
	r.RepoDir = "/work/other/thing"
	h := recheckHistory(t, r)
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h)
	if len(rr.args) != 0 || gh.views() != 0 || len(res.Items) != 1 || !strings.Contains(res.Items[0].Reason, "belongs to") {
		t.Errorf("reruns=%d views=%d items=%+v", len(rr.args), gh.views(), res.Items)
	}
}

func TestRecheckMaxIsRespected(t *testing.T) {
	var recs []histRecord
	gh := &fakeGH{prs: map[string]string{}}
	for pr := 1; pr <= 3; pr++ {
		recs = append(recs, flaggedWithArgs("acme/widget", pr, "old"))
		gh.prs[fmt.Sprintf("acme/widget#%d", pr)] = ghJSON("OPEN", "new", "", "")
	}
	h := recheckHistory(t, recs...)
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h, "--max", "2")
	if len(rr.args) != 2 {
		t.Fatalf("re-runs = %d, want 2", len(rr.args))
	}
	if third := res.Items[2]; third.Done || !strings.Contains(third.Reason, "deferred") {
		t.Errorf("third item = %+v", third)
	}
	rr2 := &fakeRerun{}
	recheck(t, gh, rr2, h) // the default is 3
	if len(rr2.args) != 3 {
		t.Errorf("default --max ran %d re-runs, want 3", len(rr2.args))
	}
}

func TestRecheckDryRunChangesNothing(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"), flaggedWithArgs("acme/widget", 6, "old1"))
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#5": ghJSON("OPEN", "new2", "", ""),
		"acme/widget#6": ghJSON("MERGED", "old1", "2026-12-02T09:00:00Z", ""),
	}}
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h, "--dry-run")
	if len(rr.args) != 0 || len(res.Items) != 2 || res.Items[0].Action != "rerun" || res.Items[1].Action != "outcome" || res.Items[0].Done || res.Items[1].Done {
		t.Errorf("reruns=%d items=%+v", len(rr.args), res.Items)
	}
	if recs, _, _ := readHistory(h); len(recs) != 2 {
		t.Errorf("a dry run changed the history: %d records", len(recs))
	}
}

func TestRecheckOnlyFollowsFlaggedPRs(t *testing.T) {
	fixed := mk("acme/widget", 5, "new2", "RED", "2026-12-02T10:00:00Z", "devin", "--pr", "5")
	flagged := flaggedWithArgs("acme/widget", 7, "x1")
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"), fixed, flagged)
	gh := &fakeGH{prs: map[string]string{"acme/widget#7": ghJSON("OPEN", "x1", "", "")}}
	_, _, res := recheck(t, gh, &fakeRerun{}, h)
	if len(res.Items) != 1 || res.Items[0].PR != 7 || gh.views() != 1 {
		t.Errorf("only PR 7 is flagged now (PR 5's latest conclusive run is RED): %+v views=%d", res.Items, gh.views())
	}
}

func TestAppendStateIfChangedRepairsAnEmptyCloseTime(t *testing.T) {
	empty := observationRec("acme/widget", 5, "old1", "NOT_RED", "2026-12-02T09:00:00Z", prMerged)
	h := recheckHistory(t, empty)
	repaired := empty
	repaired.PRClosedAt = "2026-12-02T09:00:00Z"
	if added, err := appendStateIfChanged(h, repaired); err != nil || !added {
		t.Fatalf("a filled-in close time must be recorded: added=%v err=%v", added, err)
	}
	if added, err := appendStateIfChanged(h, repaired); err != nil || added {
		t.Fatalf("the same lookup twice must write once: added=%v err=%v", added, err)
	}
	st := stateRecs(t, h)
	if len(st) != 2 || st[1].PRClosedAt != "2026-12-02T09:00:00Z" || st[1].Head != "old1" || st[1].PRState != prMerged || st[1].Source != sourceObserved {
		t.Errorf("state records = %+v", st)
	}
}

func TestAppendStateIfChangedWritesOnlyChanges(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	o := outcomeRec("acme/widget", 5, "old1", "NOT_RED", "2026-12-02T09:00:00Z", prMerged)
	steps := []struct {
		head, state string
		want        bool
	}{{"old1", prMerged, true}, {"old1", prMerged, false}, {"old1", prOpen, true}, {"old1", prOpen, false}, {"new2", prOpen, true}}
	for i, st := range steps {
		o.Head, o.PRState = st.head, st.state
		if got, err := appendStateIfChanged(h, o); err != nil || got != st.want {
			t.Fatalf("step %d: added=%v err=%v, want %v", i, got, err, st.want)
		}
	}
	if recs, _, _ := readHistory(h); len(recs) != 3 {
		t.Errorf("records = %d, want 3", len(recs))
	}
}

func TestRecheckGhMissingOrUnauthenticated(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	var errb bytes.Buffer
	missing := recheckEnv{gh: func(context.Context, ...string) ([]byte, error) { return nil, exec.ErrNotFound }, rerun: (&fakeRerun{}).run, repoOf: fakeRepoOf, now: time.Now}
	if code := recheckRun([]string{"--history", h}, io.Discard, &errb, missing); code != exitCodes["GH_UNAVAILABLE"] || exitCodes["GH_UNAVAILABLE"] != 21 {
		t.Errorf("missing gh: code %d", code)
	}
	unauth := recheckEnv{rerun: (&fakeRerun{}).run, repoOf: fakeRepoOf, now: time.Now, gh: func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "--version" {
			return nil, nil
		}
		return nil, fmt.Errorf("exit status 4: To get started with GitHub CLI, please run:  gh auth login")
	}}
	errb.Reset()
	if code := recheckRun([]string{"--history", h}, io.Discard, &errb, unauth); code != exitCodes["GH_UNAVAILABLE"] || !strings.Contains(errb.String(), "not authenticated") {
		t.Errorf("unauthenticated gh: code %d %s", code, errb.String())
	}
	if code := recheckRun([]string{"--history", h, "--max", "0"}, io.Discard, &errb, missing); code != exitCodes["USAGE"] {
		t.Errorf("--max 0: code %d", code)
	}
	if flagsProblem("GH_UNAVAILABLE") || conclusive("GH_UNAVAILABLE") {
		t.Error("a missing gh is a tool outcome, not a finding")
	}
}

// A PR that closes on a new head keeps its close time in the observation, and
// an outcome after an observation of the same head and state is still written.
func TestRecheckClosedOnNewHeadKeepsTheCloseTime(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("MERGED", "new2", "2026-12-04T09:00:00Z", "2026-12-04T09:00:00Z")}}
	rr := &fakeRerun{}
	recheck(t, gh, rr, h)
	st := stateRecs(t, h)
	if len(rr.args) != 1 || len(st) != 1 || st[0].Head != "new2" || st[0].PRState != prMerged || st[0].PRClosedAt != "2026-12-04T09:00:00Z" {
		t.Fatalf("reruns=%d states=%+v", len(rr.args), st)
	}
	outcome := stateRecord(recheckNow, sourceOutcome, timedRec{histRecord: flaggedWithArgs("acme/widget", 5, "old1")}, recheckItem{NewHead: "new2", PRState: prMerged, closedAt: "2026-12-04T09:00:00Z"})
	if added, err := appendStateIfChanged(h, outcome); err != nil || !added {
		t.Errorf("an outcome after an observation of the same head and state must be recorded: added=%v err=%v", added, err)
	}
	if added, _ := appendStateIfChanged(h, outcome); added {
		t.Error("the same outcome twice must write once")
	}
}

// A new head the --max budget deferred is reported as pending, not as an
// outcome of the old head.
func TestRecheckDeferredHeadReadsPending(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 1, "old"), flaggedWithArgs("acme/widget", 2, "old"))
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#1": ghJSON("OPEN", "new", "", ""),
		"acme/widget#2": ghJSON("MERGED", "new", "2026-12-04T09:00:00Z", "2026-12-04T09:00:00Z"),
	}}
	recheck(t, gh, &fakeRerun{}, h, "--max", "1")
	recs, _, _ := readHistory(h)
	if s := computeStats(recs, time.Time{}, "", ""); s.Outcomes.Pending != 2 || s.Outcomes.Merged != 0 || s.Outcomes.Open != 0 {
		t.Errorf("outcomes = %+v, want both PRs pending a re-run", s.Outcomes)
	}
}

// Each PR gets its own lookup deadline, a failed lookup is counted and does
// not stop the PRs after it.

func TestRecheckPerPRDeadlineAndLookupFailureCount(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 1, "old"), flaggedWithArgs("acme/widget", 2, "old"), flaggedWithArgs("acme/widget", 3, "old"))
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#2": ghJSON("OPEN", "old", "", ""),
		"acme/widget#3": ghJSON("OPEN", "old", "", ""),
	}} // #1 has no answer: a lookup failure
	var deadlines []time.Time
	env := recheckEnvOf(gh, &fakeRerun{})
	env.gh = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 1 && args[0] == "pr" {
			d, ok := ctx.Deadline()
			if !ok {
				t.Error("a PR lookup must run under a deadline")
			}
			deadlines = append(deadlines, d)
		}
		return gh.run(ctx, args...)
	}
	var out, errb bytes.Buffer
	if code := recheckRun([]string{"--history", h, "--json"}, &out, &errb, env); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	var res recheckOut
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 3 || !deadlines[1].After(deadlines[0]) || !deadlines[2].After(deadlines[1]) {
		t.Errorf("each PR needs its own deadline, got %v", deadlines)
	}
	if res.LookupFailed != 1 || len(res.Items) != 3 || !strings.Contains(errb.String(), "1 PR(s) could not be looked up") {
		t.Errorf("lookup_failed=%d items=%d stderr=%q", res.LookupFailed, len(res.Items), errb.String())
	}
}

// A PR whose re-run already ran (and failed) goes behind the PRs that never
// had a turn, so it cannot hold the --max slot forever.
func TestRecheckRotatesPastAFailedReplay(t *testing.T) {
	failed := mk("acme/widget", 1, "old", "ERROR", "2026-12-02T10:00:00Z", "devin", "--repo", "/work/x", "--pr", "1")
	failed.Cwd, failed.Trigger = "/orch", triggerRecheck
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 1, "old"), flaggedWithArgs("acme/widget", 2, "old"), failed)
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#1": ghJSON("OPEN", "new", "", ""),
		"acme/widget#2": ghJSON("OPEN", "new", "", ""),
	}}
	rr := &fakeRerun{}
	recheck(t, gh, rr, h, "--max", "1")
	if len(rr.metas) != 1 || rr.metas[0].pr != 2 {
		t.Errorf("the PR with no earlier attempt must go first, metas=%+v", rr.metas)
	}
}

// The PR title is PR state like the head: a stored --title (from an earlier
// re-run) is dropped and the title GitHub reports now is the one the re-run
// gets, so a title fixed on GitHub is seen by the next re-run.
func TestRecheckTitleIsCurrentNotStored(t *testing.T) {
	rec := flaggedWithArgs("acme/widget", 5, "old1")
	rec.Args = append(rec.Args, "--title", "chore: stale stored title")
	h := recheckHistory(t, rec)
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	if code, _, _ := recheck(t, gh, rr, h); code != 0 || len(rr.args) != 1 {
		t.Fatalf("code=%d reruns=%d", code, len(rr.args))
	}
	var titles []string
	for _, a := range rr.args[0] {
		if strings.HasPrefix(a, "--title") {
			titles = append(titles, a)
		}
	}
	if len(titles) != 1 || titles[0] != "--title=feat: a PR title" {
		t.Errorf("title flags %v, want only the current --title=feat: a PR title", titles)
	}
}

// A replay that ends before recordRun writes no run of its own, so its
// attempt time must be recorded by recheck itself; otherwise the PR takes
// the only --max slot on every call. Both PRs were observed on their new
// heads at the same earlier time, so neither observation is rewritten by
// the calls below and PR 1's attempt time would otherwise never move.
func TestRecheckFailedReplayDoesNotMonopolizeMax(t *testing.T) {
	obs := func(pr int, head string) histRecord {
		r := observationRec("acme/widget", pr, head, "NOT_RED", "2026-12-02T09:00:00Z", prOpen)
		r.Trigger = triggerRecheck
		return r
	}
	h := recheckHistory(t,
		flaggedWithArgs("acme/widget", 1, "old1"),
		flaggedWithArgs("acme/widget", 2, "old2"),
		obs(1, "new1"), obs(2, "new2"),
	)
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#1": ghJSON("OPEN", "new1", "", ""),
		"acme/widget#2": ghJSON("OPEN", "new2", "", ""),
	}}
	usage := exitCodes["USAGE"]
	rr := &fakeRerun{code: &usage} // the variant replay: USAGE, writes nothing
	env := recheckEnvOf(gh, rr)    // built as recheck() builds it
	call := func() {
		var out, errb bytes.Buffer
		if code := recheckRun([]string{"--history", h, "--json", "--max", "1"}, &out, &errb, env); code != 0 {
			t.Fatalf("recheck code %d: %s", code, errb.String())
		}
	}
	attempts := func(pr int) []histRecord {
		recs, _, err := readHistory(h)
		if err != nil {
			t.Fatal(err)
		}
		var rows []histRecord
		for _, r := range recs {
			if recordKind(r) == recAttempt && r.PR == pr {
				rows = append(rows, r)
			}
		}
		return rows
	}
	call()
	if len(rr.metas) != 1 || rr.metas[0].pr != 1 {
		t.Fatalf("first call metas = %+v, want PR 1 (oldest first, ties by repo then PR)", rr.metas)
	}
	if rows := attempts(1); len(rows) != 1 || rows[0].Trigger != triggerRecheck || rows[0].Verdict != "" || rows[0].Head != "new1" || rows[0].PrevHead != "old1" {
		t.Errorf("PR 1 attempt rows after the first call = %+v, want one attempt record on new1 from old1", rows)
	}
	call()
	if len(rr.metas) != 2 || rr.metas[1].pr != 2 {
		t.Fatalf("second call metas = %+v, want PR 2 (PR 1 must not monopolize --max)", rr.metas)
	}
	if rows := attempts(1); len(rows) != 1 {
		t.Errorf("PR 1 attempt rows = %d, want 1", len(rows))
	}
}

// Every dispatch appends one typed attempt record before the replay: it
// moves the PR's attempt time even when the replay writes no run (USAGE),
// but it is not itself a run, so stats must not count it.
func TestRecheckDispatchWritesTypedAttemptNotRun(t *testing.T) {
	h := recheckHistory(t,
		flaggedWithArgs("acme/widget", 1, "old1"),
		flaggedWithArgs("acme/widget", 2, "old2"),
	)
	gh := &fakeGH{prs: map[string]string{
		"acme/widget#1": ghJSON("OPEN", "new1", "", ""),
		"acme/widget#2": ghJSON("OPEN", "new2", "", ""),
	}}
	usage := exitCodes["USAGE"]
	rr := &fakeRerun{code: &usage}
	before, _, _ := readHistory(h)
	runsBefore := computeStats(before, time.Time{}, "", "").Runs
	env := recheckEnvOf(gh, rr)
	runReplay := env.rerun
	env.rerun = func(args []string, meta runMeta) int {
		recs, _, err := readHistory(h)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Source == "attempt" && r.Repo == meta.repo && r.PR == meta.pr && r.Head == "new1" {
				return runReplay(args, meta)
			}
		}
		t.Fatalf("typed attempt for %s#%d on new1 is missing at replay entry", meta.repo, meta.pr)
		return runReplay(args, meta)
	}
	var out, errb bytes.Buffer
	if code := recheckRun([]string{"--history", h, "--json", "--max", "1"}, &out, &errb, env); code != 0 {
		t.Fatalf("recheck code %d: %s", code, errb.String())
	}
	if len(rr.metas) != 1 || rr.metas[0].pr != 1 {
		t.Fatalf("metas = %+v, want one dispatch for PR 1", rr.metas)
	}
	recs, _, err := readHistory(h)
	if err != nil {
		t.Fatal(err)
	}
	var attempts []histRecord
	for _, r := range recs {
		if r.Source == "attempt" && r.PR == 1 {
			attempts = append(attempts, r)
		}
	}
	if len(attempts) != 1 {
		t.Errorf("attempt rows for PR 1 = %+v, want exactly one row with Source == attempt", attempts)
	} else if a := attempts[0]; a.Source != "attempt" || a.Trigger != triggerRecheck || a.Head != "new1" || a.PrevHead != "old1" || len(a.Args) != 0 || a.Verdict != "" {
		t.Errorf("attempt row = %+v, want Source=attempt trigger=recheck head=new1 prev_head=old1 no Args no Verdict", a)
	}
	if got := computeStats(recs, time.Time{}, "", "").Runs; got != runsBefore {
		t.Errorf("stats Runs after a USAGE replay = %d, want unchanged %d (an attempt is not a run)", got, runsBefore)
	}
}

// When the history cannot be written for the attempt record, recheck says
// so on stderr through its history-not-written warning instead of dropping
// the attempt silently. The file goes unwritable after the observation
// append (the second now() call is the attempt record's timestamp), so the
// warning can only come from reporting the attempt append's error.
func TestRecheckUnwritableHistoryWarnsOnAttempt(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 1, "old1"))
	defer func() { _ = os.Chmod(h, 0o600) }()
	gh := &fakeGH{prs: map[string]string{"acme/widget#1": ghJSON("OPEN", "new1", "", "")}}
	usage := exitCodes["USAGE"]
	rr := &fakeRerun{code: &usage}
	env := recheckEnvOf(gh, rr)
	nows := 0
	env.now = func() time.Time {
		nows++
		if nows == 2 {
			if err := os.Chmod(h, 0o000); err != nil {
				t.Fatal(err)
			}
		}
		return recheckNow
	}
	var out, errb bytes.Buffer
	if code := recheckRun([]string{"--history", h, "--json", "--max", "1"}, &out, &errb, env); code != 0 {
		t.Fatalf("recheck code %d: %s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "history not written") {
		t.Errorf("stderr = %q, want it to contain %q", errb.String(), "history not written")
	}
}
