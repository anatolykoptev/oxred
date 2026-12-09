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

// `oxred recheck` follows the PRs whose latest run flagged a problem: it asks
// GitHub what became of each one, re-runs oxred when the head moved, and
// records an outcome when the PR ended with no new head. The history is the one
// source: a re-run appends its record the normal way and an outcome is a record
// with source "outcome" (docs/history.md). Nothing here runs by itself; an
// orchestrator calls it.

const defaultRecheckMax = 3

// recheckEnv is what recheck reaches outside the process through, so a test
// can fake GitHub and the re-run.
type recheckEnv struct {
	gh    func(ctx context.Context, args ...string) ([]byte, error)
	rerun func(args []string, meta runMeta) int
	now   func() time.Time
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
		rerun: func(args []string, meta runMeta) int { return runMain(args, io.Discard, stderr, meta) },
		now:   time.Now,
	}
}

// recheckItem is one flagged PR's line of the plan and, unless --dry-run, of
// what was done.
type recheckItem struct {
	Repo     string `json:"repo"`
	PR       int    `json:"pr"`
	Action   string `json:"action"` // rerun, outcome or skip
	Reason   string `json:"reason"`
	Head     string `json:"head,omitempty"`     // the head of the latest recorded run
	NewHead  string `json:"new_head,omitempty"` // the head GitHub reports, when it differs
	PRState  string `json:"pr_state,omitempty"`
	Done     bool   `json:"done"`
	Verdict  string `json:"verdict,omitempty"`   // of the re-run
	ExitCode *int   `json:"exit_code,omitempty"` // of the re-run
	closedAt string // the PR's merge or close time, for the outcome record
}

type recheckOut struct {
	History string        `json:"history"`
	DryRun  bool          `json:"dry_run"`
	Items   []recheckItem `json:"items"`
}

type ghPR struct {
	State      string `json:"state"`
	HeadRefOid string `json:"headRefOid"`
	MergedAt   string `json:"mergedAt"`
	ClosedAt   string `json:"closedAt"`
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := env.gh(ctx, "--version"); err != nil {
		fmt.Fprintf(stderr, "oxred recheck: gh is not usable: %v (install gh and authenticate it)\n", err)
		return exitCodes["GH_UNAVAILABLE"]
	}
	out := recheckOut{History: path, DryRun: *dry, Items: []recheckItem{}}
	groups := groupPRs(filterRecords(recs, statsOpts{Since: sinceT, Repo: *repo}))
	keys := make([]prKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].repo != keys[j].repo {
			return keys[i].repo < keys[j].repo
		}
		return keys[i].pr < keys[j].pr
	})
	reruns := 0
	for _, k := range keys {
		g := groups[k]
		if len(g.runs) == 0 || !flagsProblem(g.runs[len(g.runs)-1].Verdict) {
			continue
		}
		it := planRecheck(ctx, env, g)
		if it.Action == "skip" && strings.HasPrefix(it.Reason, "gh:") && ghUnauthenticated(it.Reason) {
			fmt.Fprintf(stderr, "oxred recheck: gh is not authenticated: %s\n", it.Reason)
			return exitCodes["GH_UNAVAILABLE"]
		}
		last := g.runs[len(g.runs)-1]
		switch {
		case it.Action == "rerun" && reruns >= *max:
			it.Reason = fmt.Sprintf("head moved; deferred, --max %d re-runs reached", *max)
		case it.Action == "rerun" && !*dry:
			reruns++
			doRerun(env, path, last, &it)
		case it.Action == "rerun":
			reruns++
		case it.Action == "outcome" && !*dry:
			added, err := appendOutcomeOnce(path, outcomeRecord(env.now(), last, it))
			it.Done = added
			switch {
			case err != nil:
				it.Action, it.Reason = "skip", fmt.Sprintf("history not written: %v", err)
			case !added:
				it.Action, it.Reason = "skip", "outcome already recorded for this head"
			}
		}
		out.Items = append(out.Items, it)
	}
	if *asJSON {
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(stdout, string(b))
	} else {
		writeRecheck(stdout, out)
	}
	return 0
}

func ghUnauthenticated(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "gh auth login") || strings.Contains(m, "authentication required") || strings.Contains(m, "not logged in")
}

// planRecheck decides what the latest flagged run of one PR needs.
func planRecheck(ctx context.Context, env recheckEnv, g *prGroup) recheckItem {
	last := g.runs[len(g.runs)-1]
	it := recheckItem{Repo: g.key.repo, PR: g.key.pr, Head: last.Head, Action: "skip"}
	for _, o := range g.outcomes {
		if o.Head == last.Head {
			it.Reason = "outcome already recorded for this head"
			return it
		}
	}
	if len(last.Args) == 0 || last.RepoDir == "" {
		it.Reason = "no args stored: the run predates recheck and cannot be re-run"
		return it
	}
	if !strings.Contains(g.key.repo, "/") {
		it.Reason = "repo has no owner, gh cannot address it"
		return it
	}
	b, err := env.gh(ctx, "pr", "view", fmt.Sprint(g.key.pr), "-R", g.key.repo, "--json", "state,headRefOid,mergedAt,closedAt")
	var v ghPR
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		it.Reason = "gh: " + err.Error()
		return it
	}
	it.PRState = strings.ToLower(v.State)
	switch {
	case v.HeadRefOid != "" && v.HeadRefOid != last.Head:
		it.Action, it.NewHead, it.Reason = "rerun", v.HeadRefOid, "head moved since the last run"
	case v.State == "OPEN":
		it.Reason = "waiting for a fix push"
	case v.State == "MERGED" || v.State == "CLOSED":
		it.Action, it.Reason = "outcome", "PR "+it.PRState+" with no new head"
		it.closedAt = v.ClosedAt
		if v.State == "MERGED" {
			it.closedAt = v.MergedAt
		}
	default:
		it.Reason = "unknown PR state " + v.State
	}
	return it
}

func outcomeRecord(now time.Time, last timedRec, it recheckItem) histRecord {
	return histRecord{
		V: historyVersion, TS: now.UTC().Format(time.RFC3339Nano), Version: oxredVersion(), Source: sourceOutcome,
		Repo: last.Repo, PR: last.PR, Head: last.Head, Verdict: last.Verdict, ExitCode: last.ExitCode,
		RepoDir: last.RepoDir, Agent: last.Agent, Trigger: triggerRecheck, PRState: it.PRState, PRClosedAt: it.closedAt,
	}
}

// appendOutcomeOnce appends the outcome unless the history already holds one
// for the same (repo, pr, head); the check and the append are one step under
// the history lock.
func appendOutcomeOnce(path string, h histRecord) (bool, error) {
	added := false
	err := withHistory(path, func(f *os.File) error {
		existing, _, err := readHistory(path)
		if err != nil {
			return err
		}
		for _, e := range existing {
			if e.Source == sourceOutcome && canonRepo(e.Repo, "") == canonRepo(h.Repo, "") && e.PR == h.PR && e.Head == h.Head {
				return nil
			}
		}
		if err := appendRecord(f, h); err != nil {
			return err
		}
		added = true
		return nil
	})
	return added, err
}

// doRerun runs oxred again over the stored argv and fills the item with the
// result; the run appends its own history record.
func doRerun(env recheckEnv, histPath string, last timedRec, it *recheckItem) {
	code := env.rerun(rerunArgs(last.Args, last.RepoDir, histPath, it.NewHead), runMeta{trigger: triggerRecheck, prevHead: last.Head})
	it.Done, it.ExitCode = true, &code
	for v, c := range exitCodes {
		if c == code {
			it.Verdict = v
		}
	}
}

// rerunArgs is the stored argv with the checkout, the history file and the
// head pinned for this re-run. A later flag overrides an earlier one, so the
// stored argv stays verbatim and the overrides follow it: --json= sends the
// summary to stdout (discarded) instead of over the original run's file, and
// --no-history=false keeps a re-run recorded. A --pr run needs no head
// override: gh resolves the PR's current head.
func rerunArgs(stored []string, repoDir, histPath, newHead string) []string {
	args := append([]string(nil), stored...)
	args = append(args, "--repo="+repoDir, "--history="+histPath, "--no-history=false", "--json=")
	for _, a := range stored {
		if n := strings.TrimLeft(a, "-"); n == "head" || strings.HasPrefix(n, "head=") {
			args = append(args, "--head="+newHead)
			break
		}
	}
	return args
}

func writeRecheck(w io.Writer, o recheckOut) {
	if len(o.Items) == 0 {
		fmt.Fprintln(w, "nothing to recheck: no PR whose latest run flagged a problem")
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
