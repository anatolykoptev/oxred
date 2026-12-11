// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// `oxred recheck` follows the PRs whose latest conclusive run flagged a
// problem: it asks GitHub what became of each one, records what it saw, and
// re-runs oxred when the head moved. The history is the one source: a re-run
// appends its record the normal way, and each observation is a record with
// source "observation" (or "outcome" for a merged or closed PR whose head did
// not move), see docs/history.md. Nothing here runs by itself; an orchestrator
// calls it.

const defaultRecheckMax = 3

// recheckPRTimeout bounds the GitHub and checkout lookups of ONE PR, so a slow
// PR cannot expire the deadline of the PRs after it.
const recheckPRTimeout = 2 * time.Minute

// recheckEnv is what recheck reaches outside the process through, so a test
// can fake GitHub, the re-run and the checkout's identity.
type recheckEnv struct {
	gh     func(ctx context.Context, args ...string) ([]byte, error)
	rerun  func(args []string, meta runMeta) int
	repoOf func(ctx context.Context, dir string) string // the checkout's owner/name
	now    func() time.Time
}

func defaultRecheckEnv(stderr io.Writer) recheckEnv {
	return recheckEnv{
		gh: func(ctx context.Context, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "gh", args...)
			cmd.Env = cleanEnv()
			var errb bytes.Buffer
			cmd.Stderr = &errb
			out, err := cmd.Output()
			if err != nil && !errors.Is(err, exec.ErrNotFound) {
				err = fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
			}
			return out, err
		},
		rerun:  func(args []string, meta runMeta) int { return runMain(args, io.Discard, stderr, meta) },
		repoOf: repoName,
		now:    time.Now,
	}
}

// recheckItem is one flagged PR's line of the plan and, unless --dry-run, of
// what was done.
type recheckItem struct {
	Repo     string `json:"repo"`
	PR       int    `json:"pr"`
	Action   string `json:"action"` // rerun, outcome or skip
	Reason   string `json:"reason"`
	Head     string `json:"head,omitempty"`     // the head of the latest conclusive run
	NewHead  string `json:"new_head,omitempty"` // the head GitHub reports, when it differs
	PRState  string `json:"pr_state,omitempty"`
	Done     bool   `json:"done"`
	Verdict  string `json:"verdict,omitempty"`   // of the re-run
	ExitCode *int   `json:"exit_code,omitempty"` // of the re-run
	base     string // the base GitHub reported, for the re-run
	title    string // the PR title GitHub reports, for the policy stage's title rules
	closedAt string // the PR's merge or close time
}

type recheckOut struct {
	History string `json:"history"`
	DryRun  bool   `json:"dry_run"`
	// LookupFailed counts the PRs whose lookup failed (gh error, timeout): they
	// were not rechecked in this call.
	LookupFailed int           `json:"lookup_failed"`
	Items        []recheckItem `json:"items"`
}

type ghPR struct {
	State      string `json:"state"`
	HeadRefOid string `json:"headRefOid"`
	BaseRefOid string `json:"baseRefOid"`
	MergedAt   string `json:"mergedAt"`
	ClosedAt   string `json:"closedAt"`
	Title      string `json:"title"`
}

func recheckMain(args []string, stdout, stderr io.Writer) int {
	return recheckRun(args, stdout, stderr, defaultRecheckEnv(stderr))
}

func recheckRun(args []string, stdout, stderr io.Writer, env recheckEnv) int {
	fs := flag.NewFlagSet("oxred recheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hist := fs.String("history", "", "history file (default: $OXRED_HISTORY, else the OS state directory)")
	since := fs.String("since", "", "only PRs with a run on or after this date (YYYY-MM-DD or RFC 3339)")
	repo := fs.String("repo", "", "only this repo (owner/name)")
	max := fs.Int("max", defaultRecheckMax, "re-run oxred at most this many times in this call (sequentially)")
	dry := fs.Bool("dry-run", false, "print the plan, change nothing")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitCodes["USAGE"]
	}
	if fs.NArg() > 0 || *max < 1 {
		fmt.Fprintln(stderr, "oxred recheck: unexpected argument or --max below 1")
		return exitCodes["USAGE"]
	}
	var sinceT time.Time
	if *since != "" {
		t, err := time.Parse("2006-01-02", *since)
		if err != nil {
			t, err = time.Parse(time.RFC3339Nano, *since)
		}
		if err != nil {
			fmt.Fprintf(stderr, "oxred recheck: --since %q: use YYYY-MM-DD or RFC 3339\n", *since)
			return exitCodes["USAGE"]
		}
		sinceT = t
	}
	path, err := historyPath(*hist)
	if err != nil {
		fmt.Fprintln(stderr, "oxred recheck:", err)
		return exitCodes["ERROR"]
	}
	recs, _, err := readHistory(path)
	if err != nil {
		fmt.Fprintln(stderr, "oxred recheck:", err)
		return exitCodes["ERROR"]
	}
	vctx, vcancel := context.WithTimeout(context.Background(), recheckPRTimeout)
	_, verr := env.gh(vctx, "--version")
	vcancel()
	if err := verr; err != nil {
		fmt.Fprintf(stderr, "oxred recheck: gh is not usable: %v (install gh and authenticate it)\n", err)
		return exitCodes["GH_UNAVAILABLE"]
	}
	out := recheckOut{History: path, DryRun: *dry, Items: []recheckItem{}}
	groups := groupPRs(filterRecords(recs, statsOpts{Since: sinceT, Repo: *repo}))
	keys := make([]prKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	// PRs whose last re-run attempt is oldest (or that were never re-run) go
	// first, so a PR whose replay keeps failing cannot take every --max slot
	// call after call and starve the PRs behind it.
	attempted := map[prKey]time.Time{}
	for k, g := range groups {
		attempted[k] = lastRecheckAttempt(g)
	}
	sort.Slice(keys, func(i, j int) bool {
		if ai, aj := attempted[keys[i]], attempted[keys[j]]; !ai.Equal(aj) {
			return ai.Before(aj)
		}
		if keys[i].repo != keys[j].repo {
			return keys[i].repo < keys[j].repo
		}
		return keys[i].pr < keys[j].pr
	})
	reruns := 0
	for _, k := range keys {
		g := groups[k]
		li := lastConclusive(g.runs)
		if li < 0 || !flagsProblem(g.runs[li].Verdict) {
			continue
		}
		last := g.runs[li]
		pctx, pcancel := context.WithTimeout(context.Background(), recheckPRTimeout)
		it := planRecheck(pctx, env, g, last)
		pcancel()
		if strings.HasPrefix(it.Reason, "gh:") {
			out.LookupFailed++
		}
		if strings.HasPrefix(it.Reason, "gh:") && ghUnauthenticated(it.Reason) {
			fmt.Fprintf(stderr, "oxred recheck: gh is not authenticated: %s\n", it.Reason)
			return exitCodes["GH_UNAVAILABLE"]
		}
		if it.PRState != "" && !*dry {
			// every successful lookup is recorded; a merged or closed PR whose head
			// did not move is the outcome record, anything else an observation
			src := sourceObserved
			if it.Action == "outcome" {
				src = sourceOutcome
			}
			added, err := appendStateIfChanged(path, stateRecord(env.now(), src, last, it))
			if err != nil {
				fmt.Fprintf(stderr, "oxred recheck: warning: history not written: %v\n", err)
			}
			if it.Action == "outcome" {
				it.Done = added
				if !added {
					it.Action, it.Reason = "skip", "outcome already recorded for this head"
				}
			}
		}
		switch {
		case it.Action == "rerun" && reruns >= *max:
			it.Reason = fmt.Sprintf("head moved; deferred, --max %d re-runs reached", *max)
		case it.Action == "rerun" && !*dry:
			reruns++
			doRerun(env, path, g, last, &it)
		case it.Action == "rerun":
			reruns++
		}
		out.Items = append(out.Items, it)
	}
	if out.LookupFailed > 0 {
		fmt.Fprintf(stderr, "oxred recheck: warning: %d PR(s) could not be looked up and were not rechecked\n", out.LookupFailed)
	}
	if *asJSON {
		b, err := marshalReport(out)
		if err != nil {
			fmt.Fprintln(stderr, "oxred recheck:", err)
			return exitCodes["ERROR"]
		}
		fmt.Fprintln(stdout, string(b))
	} else {
		writeRecheck(stdout, out)
	}
	return 0
}

// lastRecheckAttempt is the newest record recheck wrote for the PR (a re-run
// or a lookup), zero when it never touched it.
func lastRecheckAttempt(g *prGroup) time.Time {
	var t time.Time
	for _, rs := range [][]timedRec{g.runs, g.states} {
		for _, r := range rs {
			if r.Trigger == triggerRecheck && r.at.After(t) {
				t = r.at
			}
		}
	}
	return t
}

func ghUnauthenticated(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "gh auth login") || strings.Contains(m, "authentication required") || strings.Contains(m, "not logged in")
}

// planRecheck decides what the latest conclusive flagged run of one PR needs.
// The repo, PR, base and head it resolves here are the ones the run uses.
func planRecheck(ctx context.Context, env recheckEnv, g *prGroup, last timedRec) recheckItem {
	it := recheckItem{Repo: g.key.repo, PR: g.key.pr, Head: last.Head, Action: "skip"}
	if len(last.Args) == 0 || last.RepoDir == "" {
		it.Reason = "no args stored: the run predates recheck and cannot be re-run"
		return it
	}
	if !strings.Contains(g.key.repo, "/") {
		it.Reason = "repo has no owner, gh cannot address it"
		return it
	}
	if got := canonRepo(env.repoOf(ctx, last.RepoDir), ""); got != g.key.repo {
		it.Reason = fmt.Sprintf("checkout %s belongs to %q, not %q", last.RepoDir, got, g.key.repo)
		return it
	}
	b, err := env.gh(ctx, "pr", "view", fmt.Sprint(g.key.pr), "-R", g.key.repo, "--json", "state,headRefOid,baseRefOid,mergedAt,closedAt,title")
	var v ghPR
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		it.Reason = "gh: " + err.Error()
		return it
	}
	it.PRState, it.NewHead, it.base, it.title = strings.ToLower(v.State), v.HeadRefOid, v.BaseRefOid, v.Title
	// the end time belongs to the observation whatever the replay decision is:
	// a PR that closes on a new head must not lose when it ended
	switch v.State {
	case "MERGED":
		it.closedAt = v.MergedAt
	case "CLOSED":
		it.closedAt = v.ClosedAt
	}
	switch {
	case v.HeadRefOid != "" && v.HeadRefOid != last.Head:
		if v.BaseRefOid == "" {
			it.Reason = "gh returned no base commit"
			return it
		}
		it.Action, it.Reason = "rerun", "head moved since the last conclusive run"
	case v.State == "OPEN":
		it.NewHead, it.Reason = "", "waiting for a fix push"
	case v.State == "MERGED" || v.State == "CLOSED":
		it.NewHead = ""
		it.Action, it.Reason = "outcome", "PR "+it.PRState+" with no new head"
	default:
		it.PRState, it.Reason = "", "unknown PR state "+v.State
	}
	return it
}

// stateRecord is what recheck saw on GitHub: the PR's state and head at now.
func stateRecord(now time.Time, source string, last timedRec, it recheckItem) histRecord {
	head := it.NewHead
	if head == "" {
		head = last.Head
	}
	return histRecord{
		V: historyVersion, TS: now.UTC().Format(time.RFC3339Nano), Version: oxredVersion(), Source: source,
		Repo: last.Repo, PR: last.PR, Head: head, Verdict: last.Verdict, ExitCode: last.ExitCode,
		RepoDir: last.RepoDir, Agent: last.Agent, Trigger: triggerRecheck, PRState: it.PRState, PRClosedAt: it.closedAt,
	}
}

// appendStateIfChanged appends the observation unless the PR's newest state
// record already says the same (source, head, state and close time): a repeat
// lookup writes nothing, an outcome after an observation of the same head is
// still written (its source differs), while a reopened PR, a new push or a close
// time filled in later is a change and is recorded. The check and the append
// are one step under the history lock.
func appendStateIfChanged(path string, h histRecord) (bool, error) {
	added := false
	err := withHistory(path, func(f *os.File) error {
		existing, _, err := readHistory(path)
		if err != nil {
			return err
		}
		for i := len(existing) - 1; i >= 0; i-- {
			e := existing[i]
			if !isStateSource(e.Source) || e.PR != h.PR || canonRepo(e.Repo, "") != canonRepo(h.Repo, "") {
				continue
			}
			if e.Head == h.Head && e.PRState == h.PRState && e.Source == h.Source && e.PRClosedAt == h.PRClosedAt {
				return nil
			}
			break
		}
		if err := appendRecord(f, h); err != nil {
			return err
		}
		added = true
		return nil
	})
	return added, err
}

// doRerun runs oxred again over the stored argv, under the identity recheck
// planned, and fills the item with the result; the run appends its own record.
// A replay that ends before recordRun (an early USAGE verdict, say) appends
// nothing, so its attempt time would never move and the PR would take the
// --max slot on every call: count this PR's recheck runs around the replay
// and, when the count did not grow, append one run-shaped attempt record
// (no Args, so it is never replayed itself). A history read or write error
// here is not fatal and is ignored (doRerun has no stderr of its own).
func doRerun(env recheckEnv, histPath string, g *prGroup, last timedRec, it *recheckItem) {
	args := rerunArgs(last.Args, last.Cwd, last.RepoDir, histPath, it.base, it.NewHead)
	if it.title != "" {
		// the re-run pins base and head, so the PR title travels as a flag;
		// it is PR state like the head (--title is replaced, never replayed),
		// so a title fixed on GitHub is the one the next re-run sees
		args = append(args, "--title="+it.title)
	}
	meta := runMeta{trigger: triggerRecheck, prevHead: last.Head, repo: g.key.repo, pr: g.key.pr}
	countRecheckRuns := func() int {
		recs, _, _ := readHistory(histPath)
		n := 0
		for _, r := range recs {
			if !isStateSource(r.Source) && r.PR == g.key.pr && canonRepo(r.Repo, "") == canonRepo(g.key.repo, "") && r.Trigger == triggerRecheck {
				n++
			}
		}
		return n
	}
	before := countRecheckRuns()
	code := env.rerun(args, meta)
	it.Done, it.ExitCode = true, &code
	for v, c := range exitCodes {
		if c == code {
			it.Verdict = v
		}
	}
	if countRecheckRuns() <= before {
		head := it.NewHead
		if head == "" {
			head = last.Head
		}
		_ = appendHistory(histPath, histRecord{
			V: historyVersion, TS: env.now().UTC().Format(time.RFC3339Nano), Version: oxredVersion(),
			Repo: last.Repo, PR: last.PR, Head: head, PrevHead: last.Head,
			Verdict: it.Verdict, ExitCode: code,
			RepoDir: last.RepoDir, Cwd: last.Cwd, Agent: last.Agent, Trigger: triggerRecheck,
		})
	}
}

func writeRecheck(w io.Writer, o recheckOut) {
	if len(o.Items) == 0 {
		fmt.Fprintln(w, "nothing to recheck: no PR whose latest conclusive run flagged a problem")
		return
	}
	for _, it := range o.Items {
		state := ""
		if o.DryRun && it.Action != "skip" {
			state = " (dry run)"
		} else if it.Action != "skip" && !it.Done {
			state = " (not done)"
		}
		extra := ""
		if it.ExitCode != nil {
			extra = fmt.Sprintf(" -> %s (exit %d)", it.Verdict, *it.ExitCode)
		}
		fmt.Fprintf(w, "%s#%d  %s%s: %s%s\n", it.Repo, it.PR, it.Action, state, it.Reason, extra)
	}
}
