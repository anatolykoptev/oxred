// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeGH answers `gh pr view N -R repo --json ...` from a table and counts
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
	if len(args) >= 5 && args[0] == "pr" && args[1] == "view" {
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
}

func (f *fakeRerun) run(args []string, meta runMeta) int {
	f.args, f.metas = append(f.args, args), append(f.metas, meta)
	return exitCodes["RED"]
}

func ghJSON(state, head, merged, closed string) string {
	return fmt.Sprintf(`{"state":%q,"headRefOid":%q,"mergedAt":%q,"closedAt":%q}`, state, head, merged, closed)
}

var recheckNow = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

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

func recheck(t *testing.T, gh *fakeGH, rr *fakeRerun, h string, extra ...string) (int, string, recheckOut) {
	t.Helper()
	var out, errb bytes.Buffer
	env := recheckEnv{gh: gh.run, rerun: rr.run, now: func() time.Time { return recheckNow }}
	code := recheckRun(append([]string{"--history", h, "--json"}, extra...), &out, &errb, env)
	var res recheckOut
	if code == 0 {
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("recheck JSON: %v\n%s", err, out.String())
		}
	}
	return code, errb.String(), res
}

func flaggedWithArgs(repo string, pr int, head string) histRecord {
	return mk(repo, pr, head, "NOT_RED", "2026-12-01T10:00:00Z", "devin", "--repo", "/work/x", "--pr", fmt.Sprint(pr))
}

func TestRecheckHeadChangedReruns(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "new2", "", "")}}
	rr := &fakeRerun{}
	code, _, res := recheck(t, gh, rr, h)
	if code != 0 || len(rr.args) != 1 || len(res.Items) != 1 || res.Items[0].Action != "rerun" || !res.Items[0].Done {
		t.Fatalf("code=%d reruns=%d items=%+v", code, len(rr.args), res.Items)
	}
	if rr.metas[0] != (runMeta{trigger: triggerRecheck, prevHead: "old1"}) {
		t.Errorf("meta = %+v", rr.metas[0])
	}
	if got := rr.args[0]; !reflect.DeepEqual(got[:4], []string{"--repo", "/work/x", "--pr", "5"}) || !contains(got, "--repo=/work/acme/widget") {
		t.Errorf("re-run args = %v", got)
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

func TestRecheckBaseHeadArgsGetTheNewHead(t *testing.T) {
	got := rerunArgs([]string{"--repo", ".", "--base", "main", "--head", "HEAD", "--json", "r.json", "--history", "other"}, "/work/x", "/h.jsonl", "abc123")
	for _, w := range []string{"--head=abc123", "--repo=/work/x", "--history=/h.jsonl", "--no-history=false", "--json="} {
		if !contains(got, w) {
			t.Errorf("args lack %s: %v", w, got)
		}
	}
	if pr := rerunArgs([]string{"--pr", "3"}, "/w", "/h", "abc"); contains(pr, "--head=abc") {
		t.Errorf("a --pr run must not get a --head override: %v", pr)
	}
}

// The whole path with the real run: the re-run appends its own record, linked
// to the run it follows, with the author lane carried through the stored args.
func TestRecheckRerunRecordsPrevHead(t *testing.T) {
	f := newFixture(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n", "a.go": "package x\n"}, map[string]string{"a.go": "package x\n\nfunc F() int { return 1 }\n"})
	head1 := gitT(t, f.dir, "rev-parse", "HEAD")
	gitT(t, f.dir, "commit", "-q", "--allow-empty", "-m", "fix push")
	head2 := gitT(t, f.dir, "rev-parse", "HEAD")
	h := filepath.Join(t.TempDir(), "h.jsonl")
	first := mk("acme/widget", 5, head1, "NO_TESTS", "2026-12-01T10:00:00Z", "devin",
		"--repo", f.dir, "--base", f.base, "--head", head1, "--agent", "devin", "--no-coverage", "--no-line-mutants")
	first.RepoDir = f.dir
	if err := appendHistory(h, first); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", head2, "", "")}}
	env := recheckEnv{gh: gh.run, now: func() time.Time { return recheckNow },
		rerun: func(args []string, meta runMeta) int { return runMain(args, io.Discard, &stderr, meta) }}
	if code := recheckRun([]string{"--history", h}, &bytes.Buffer{}, &stderr, env); code != 0 {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	recs, _, _ := readHistory(h)
	if len(recs) != 2 {
		t.Fatalf("records = %d, stderr: %s", len(recs), stderr.String())
	}
	r := recs[1]
	if r.Trigger != triggerRecheck || r.PrevHead != head1 || r.Head != head2 || r.Agent != "devin" || len(r.Args) == 0 {
		t.Errorf("re-run record = %+v", r)
	}
}

func TestRecheckUnchangedOpenRunsNothing(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("OPEN", "old1", "", "")}}
	rr := &fakeRerun{}
	_, _, res := recheck(t, gh, rr, h)
	if len(rr.args) != 0 || res.Items[0].Action != "skip" || !strings.Contains(res.Items[0].Reason, "waiting for a fix push") {
		t.Errorf("reruns=%d items=%+v", len(rr.args), res.Items)
	}
	if recs, _, _ := readHistory(h); len(recs) != 1 {
		t.Errorf("history grew to %d records", len(recs))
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
	recs, _, _ := readHistory(h)
	var outcomes []histRecord
	for _, r := range recs {
		if r.Source == sourceOutcome {
			outcomes = append(outcomes, r)
		}
	}
	if len(outcomes) != 1 || len(rr.args) != 0 {
		t.Fatalf("outcomes=%d reruns=%d records=%d", len(outcomes), len(rr.args), len(recs))
	}
	if o := outcomes[0]; o.PRState != prMerged || o.PRClosedAt != "2026-12-02T09:00:00Z" || o.Verdict != "NOT_RED" || o.Head != "old1" || o.Agent != "devin" || o.TS != recheckNow.Format(time.RFC3339Nano) {
		t.Errorf("outcome = %+v", o)
	}
	// stats reads it as merged-as-flagged and not as a run
	if s := computeStats(recs, time.Time{}, "", ""); s.Outcomes.Merged != 1 || s.Runs != 1 {
		t.Errorf("stats: merged=%d runs=%d", s.Outcomes.Merged, s.Runs)
	}
}

func TestRecheckClosedUsesClosedAt(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	gh := &fakeGH{prs: map[string]string{"acme/widget#5": ghJSON("CLOSED", "old1", "", "2026-12-03T09:00:00Z")}}
	recheck(t, gh, &fakeRerun{}, h)
	recs, _, _ := readHistory(h)
	if o := recs[len(recs)-1]; o.Source != sourceOutcome || o.PRState != prClosed || o.PRClosedAt != "2026-12-03T09:00:00Z" {
		t.Errorf("outcome = %+v", o)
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
	// the default is 3
	rr2 := &fakeRerun{}
	recheck(t, gh, rr2, h)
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

func TestRecheckOnlyFollowsTheLatestFlaggedRun(t *testing.T) {
	cleanLater := flaggedWithArgs("acme/widget", 5, "old1")
	fixed := mk("acme/widget", 5, "new2", "RED", "2026-12-02T10:00:00Z", "devin", "--pr", "5")
	h := recheckHistory(t, cleanLater, fixed)
	gh := &fakeGH{prs: map[string]string{}}
	_, _, res := recheck(t, gh, &fakeRerun{}, h)
	if len(res.Items) != 0 || gh.views() != 0 {
		t.Errorf("a PR whose latest run is RED must not be rechecked: %+v", res.Items)
	}
}

// The dedup under the history lock stands on its own: two recheck calls racing
// past the planning check still add one outcome.
func TestAppendOutcomeOnceIsIdempotentPerHead(t *testing.T) {
	h := filepath.Join(t.TempDir(), "h.jsonl")
	o := outcomeRec("acme/widget", 5, "old1", "NOT_RED", "2026-12-02T09:00:00Z", prMerged)
	for i, want := range []bool{true, false} {
		if got, err := appendOutcomeOnce(h, o); err != nil || got != want {
			t.Fatalf("call %d: added=%v err=%v, want %v", i, got, err, want)
		}
	}
	o.Head = "new2"
	if got, _ := appendOutcomeOnce(h, o); !got {
		t.Error("an outcome on a different head must be recorded")
	}
	if recs, _, _ := readHistory(h); len(recs) != 2 {
		t.Errorf("records = %d, want 2", len(recs))
	}
}

func TestRecheckGhMissingOrUnauthenticated(t *testing.T) {
	h := recheckHistory(t, flaggedWithArgs("acme/widget", 5, "old1"))
	var errb bytes.Buffer
	missing := recheckEnv{gh: func(context.Context, ...string) ([]byte, error) { return nil, exec.ErrNotFound }, rerun: (&fakeRerun{}).run, now: time.Now}
	if code := recheckRun([]string{"--history", h}, io.Discard, &errb, missing); code != exitCodes["GH_UNAVAILABLE"] {
		t.Errorf("missing gh: code %d", code)
	}
	unauth := recheckEnv{rerun: (&fakeRerun{}).run, now: time.Now, gh: func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "--version" {
			return nil, nil
		}
		return nil, fmt.Errorf("exit status 4: To get started with GitHub CLI, please run:  gh auth login")
	}}
	if code := recheckRun([]string{"--history", h}, io.Discard, &errb, unauth); code != exitCodes["GH_UNAVAILABLE"] {
		t.Errorf("unauthenticated gh: code %d", code)
	}
	if code := recheckRun([]string{"--history", h, "--max", "0"}, io.Discard, &errb, missing); code != exitCodes["USAGE"] {
		t.Errorf("--max 0: code %d", code)
	}
	if flagsProblem("GH_UNAVAILABLE") {
		t.Error("a missing gh is a tool outcome, not a finding")
	}
}
