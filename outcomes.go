// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// What happened to each flagged PR, and on which attempt each PR came clean.
// Everything here derives from the history records; `oxred stats` prints it and
// `oxred recheck` writes the records it needs (docs/history.md).

// The outcome of a flagged PR, one row of the "Outcomes of flagged PRs" block.
const (
	outFixed        = "fixed"
	outStillFlagged = "still flagged after fix push"
	outMerged       = "merged as flagged"
	outClosed       = "closed"
	outPending      = "new head, rerun pending"
	outOpen         = "open, no new push"
	outNotFollowed  = "not followed"
	outNotFlagged   = "not flagged"
)

// outcomeStats counts the PRs that were flagged at least once, each in
// exactly one row. MedianFixSeconds is the median time from a fixed PR's first
// flag to the run that fixed it; it is omitted when no PR was fixed.
type outcomeStats struct {
	Fixed            int      `json:"fixed"`
	StillFlagged     int      `json:"still_flagged_after_fix_push"`
	Merged           int      `json:"merged_as_flagged"`
	Closed           int      `json:"closed"`
	Pending          int      `json:"new_head_rerun_pending"`
	Open             int      `json:"open_no_new_push"`
	NotFollowed      int      `json:"not_followed"`
	MedianFixSeconds *float64 `json:"median_fix_seconds,omitempty"`
}

// attemptStats says on which attempt PRs came clean. An attempt is a run on a
// distinct head, numbered per PR in time order; a re-run of the same head is
// not a new attempt. MeanAttempts is over the PRs that came clean.
type attemptStats struct {
	PRs          int     `json:"prs"`
	Clean1       int     `json:"clean_attempt_1"`
	Clean2       int     `json:"clean_attempt_2"`
	Clean3       int     `json:"clean_attempt_3"`
	Clean4Plus   int     `json:"clean_attempt_4_plus"`
	Never        int     `json:"never_clean_yet"`
	MeanAttempts float64 `json:"mean_attempts_to_clean,omitempty"`
}

const agentNone = "unspecified"

func agentLabel(h histRecord) string {
	if a := strings.TrimSpace(h.Agent); a != "" {
		return a
	}
	return agentNone
}

// cleanVerdict: a run that did not flag a problem and did judge the change
// (the tool outcomes ERROR and USAGE are not a clean bill).
func cleanVerdict(v string) bool {
	_, known := exitCodes[v]
	return known && !flagsProblem(v) && v != "ERROR" && v != "USAGE"
}

type timedRec struct {
	histRecord
	at time.Time
}

type prKey struct {
	repo string
	pr   int
}

// prGroup is one PR's runs, its state records (what recheck observed on
// GitHub: Source observation or outcome) and its attempt records (one per
// recheck dispatch), each in time order.
type prGroup struct {
	key      prKey
	runs     []timedRec
	states   []timedRec
	attempts []timedRec
}

// recKind classifies a history record: a run oxred judged, a state recheck
// observed, or an attempt recheck dispatched (typed, never replayed, no
// verdict). Every reader asks recordKind instead of testing Source directly.
type recKind int

const (
	recRun recKind = iota
	recState
	recAttempt
)

func recordKind(h histRecord) recKind {
	switch h.Source {
	case sourceAttempt:
		return recAttempt
	case sourceOutcome, sourceObserved:
		return recState
	default:
		return recRun
	}
}

// conclusive: a run that judged the change. A tool failure (ERROR) says
// nothing about the PR, so it never moves a PR between outcome rows and never
// hides an earlier finding from follow-up.
func conclusive(v string) bool {
	_, known := exitCodes[v]
	return known && v != "ERROR" && v != "USAGE" && v != "GH_UNAVAILABLE"
}

// lastConclusive is the index of the latest conclusive run, -1 when none.
func lastConclusive(runs []timedRec) int {
	for i := len(runs) - 1; i >= 0; i-- {
		if conclusive(runs[i].Verdict) {
			return i
		}
	}
	return -1
}

func (g *prGroup) agent() string {
	for _, r := range g.runs {
		if a := agentLabel(r.histRecord); a != agentNone {
			return a
		}
	}
	return agentNone
}

type statsOpts struct {
	Since              time.Time
	Repo, Owner, Agent string
	Now                time.Time // the end of the trend window; zero = the current time
}

func (o statsOpts) now() time.Time {
	if o.Now.IsZero() {
		return time.Now()
	}
	return o.Now
}

// filterRecords applies --since, --repo and --agent; repos come back
// canonical. Every statistic and the recheck candidate list read through it.
func filterRecords(recs []histRecord, o statsOpts) []timedRec {
	want := canonRepo(o.Repo, o.Owner)
	wantAgent := strings.ToLower(strings.TrimSpace(o.Agent))
	var out []timedRec
	for _, h := range recs {
		ts, err := time.Parse(time.RFC3339Nano, h.TS)
		if err != nil || ts.Before(o.Since) {
			continue
		}
		h.Repo = canonRepo(h.Repo, o.Owner)
		if want != "" && h.Repo != want {
			continue
		}
		if wantAgent != "" && strings.ToLower(agentLabel(h)) != wantAgent {
			continue
		}
		out = append(out, timedRec{h, ts})
	}
	return out
}

// groupPRs groups records by (repo, pr); runs without a PR number are not
// followed. Runs are in time order, ties in file order.
func groupPRs(recs []timedRec) map[prKey]*prGroup {
	groups := map[prKey]*prGroup{}
	for _, r := range recs {
		if r.PR <= 0 {
			continue
		}
		k := prKey{r.Repo, r.PR}
		g := groups[k]
		if g == nil {
			g = &prGroup{key: k}
			groups[k] = g
		}
		switch recordKind(r.histRecord) {
		case recState:
			g.states = append(g.states, r)
		case recAttempt:
			g.attempts = append(g.attempts, r)
		default:
			g.runs = append(g.runs, r)
		}
	}
	for _, g := range groups {
		sort.SliceStable(g.runs, func(i, j int) bool { return g.runs[i].at.Before(g.runs[j].at) })
		sort.SliceStable(g.states, func(i, j int) bool { return g.states[i].at.Before(g.states[j].at) })
		sort.SliceStable(g.attempts, func(i, j int) bool { return g.attempts[i].at.Before(g.attempts[j].at) })
	}
	return groups
}

// headKey identifies a run's head; a run that failed before resolving one is
// its own head (as in importKey).
func headKey(h histRecord) string {
	if h.Head == "" {
		return "ts:" + h.TS
	}
	return h.Head
}

// attemptNumbers numbers the runs by distinct head in order of first
// appearance: a repeat of an earlier head keeps that head's number.
func attemptNumbers(runs []timedRec) []int {
	seen := map[string]int{}
	out := make([]int, len(runs))
	for i, r := range runs {
		k := headKey(r.histRecord)
		n, ok := seen[k]
		if !ok {
			n = len(seen) + 1
			seen[k] = n
		}
		out[i] = n
	}
	return out
}

// fixedRun returns the index of the run that fixed the PR and the index of
// the first flagged run (-1 when none). Only conclusive runs count. A run is
// the fix when it is clean on a head other than the unresolved flagged one: a
// clean repeat on the flagged head is not a fix push, and it does not clear
// the finding either (a flaky pass must not hide the flag from a later clean
// head), and an ERROR in between is neither a finding nor a fix.
func fixedRun(g *prGroup) (fix, firstFlag int, ok bool) {
	firstFlag = -1
	flaggedHead := "" // head of the newest flagged run, until a fix push clears it
	for i, r := range g.runs {
		if !conclusive(r.Verdict) {
			continue
		}
		if flagsProblem(r.Verdict) {
			if firstFlag < 0 {
				firstFlag = i
			}
			flaggedHead = headKey(r.histRecord)
		} else if flaggedHead != "" && headKey(r.histRecord) != flaggedHead {
			return i, firstFlag, true
		}
	}
	return 0, firstFlag, false
}

// latestState is the newest state record of the PR, nil when recheck never
// observed it.
func latestState(g *prGroup) *timedRec {
	if len(g.states) == 0 {
		return nil
	}
	return &g.states[len(g.states)-1]
}

// classifyOutcome returns the outcome row of a PR, or "" when it was never
// flagged. "open, no new push" is an observed open PR; a PR recheck never
// observed, or that stored no args, is "not followed". The newest observation
// wins, so a reopened PR is open again. An observation of a head no
// conclusive run has judged (recheck saw the push but has not re-run yet, e.g.
// deferred by --max) says nothing about that head: "new head, rerun pending".
func classifyOutcome(g *prGroup) string {
	_, firstFlag, fixed := fixedRun(g)
	if firstFlag < 0 {
		return ""
	}
	if fixed {
		return outFixed
	}
	st := latestState(g)
	if st != nil && st.Head != "" && !judgedHead(g, st.Head) {
		return outPending
	}
	if st != nil {
		switch st.PRState {
		case prMerged:
			return outMerged
		case prClosed:
			return outClosed
		}
	}
	flaggedHeads := map[string]bool{}
	for _, r := range g.runs {
		if conclusive(r.Verdict) && flagsProblem(r.Verdict) {
			flaggedHeads[headKey(r.histRecord)] = true
		}
	}
	switch {
	case len(flaggedHeads) > 1:
		return outStillFlagged
	case st == nil || len(g.runs[len(g.runs)-1].Args) == 0:
		return outNotFollowed
	}
	return outOpen
}

// judgedHead: a conclusive run was made on this head.
func judgedHead(g *prGroup, head string) bool {
	for _, r := range g.runs {
		if conclusive(r.Verdict) && r.Head == head {
			return true
		}
	}
	return false
}

const (
	prOpen   = "open"
	prMerged = "merged"
	prClosed = "closed"
)

func median(xs []float64) float64 {
	sort.Float64s(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// add counts a PR that came clean on the given attempt (0 = never).
func (a *attemptStats) add(attempt int) {
	a.PRs++
	switch {
	case attempt == 0:
		a.Never++
	case attempt == 1:
		a.Clean1++
	case attempt == 2:
		a.Clean2++
	case attempt == 3:
		a.Clean3++
	default:
		a.Clean4Plus++
	}
}

// finish sets MeanAttempts from the sum of the clean PRs' attempt numbers.
func (a *attemptStats) finish(sum int) {
	if n := a.PRs - a.Never; n > 0 {
		a.MeanAttempts = float64(sum) / float64(n)
	}
}

// cleanAttempt is the attempt number on which the PR first came clean, 0 when
// it has not.
func cleanAttempt(g *prGroup) int {
	nums := attemptNumbers(g.runs)
	for i, r := range g.runs {
		if cleanVerdict(r.Verdict) {
			return nums[i]
		}
	}
	return 0
}

func isoWeek(t time.Time) string {
	y, w := t.UTC().ISOWeek()
	return fmt.Sprintf("%d-W%02d", y, w)
}

// followPRs fills the PR-level numbers of s from the grouped records.
func followPRs(s *statsOut, groups map[prKey]*prGroup) {
	var fixSecs []float64
	attemptSum := map[string]int{}
	totalSum := 0
	for _, g := range groups {
		if len(g.runs) == 0 {
			continue
		}
		s.PRs.Distinct++
		if len(g.runs) > 1 {
			s.PRs.Rerun++
		}
		flagged, redAfter := false, false
		for _, r := range g.runs {
			redAfter = redAfter || (flagged && r.Verdict == "RED")
			flagged = flagged || flagsProblem(r.Verdict)
		}
		if flagged {
			s.PRs.EverFlagged++
		}
		if redAfter {
			s.PRs.FlaggedThenRed++
		}
		switch classifyOutcome(g) {
		case outFixed:
			s.Outcomes.Fixed++
			fix, first, _ := fixedRun(g)
			fixSecs = append(fixSecs, g.runs[fix].at.Sub(g.runs[first].at).Seconds())
			wk := isoWeek(g.runs[fix].at)
			ws := s.ByWeek[wk]
			ws.Fixed++
			s.ByWeek[wk] = ws
		case outStillFlagged:
			s.Outcomes.StillFlagged++
		case outMerged:
			s.Outcomes.Merged++
		case outClosed:
			s.Outcomes.Closed++
		case outPending:
			s.Outcomes.Pending++
		case outOpen:
			s.Outcomes.Open++
		case outNotFollowed:
			s.Outcomes.NotFollowed++
		}
		n, ag := cleanAttempt(g), g.agent()
		as := s.ByAgent[ag]
		as.add(n)
		s.ByAgent[ag] = as
		s.Attempts.add(n)
		attemptSum[ag] += n
		totalSum += n
	}
	for ag, as := range s.ByAgent {
		as.finish(attemptSum[ag])
		s.ByAgent[ag] = as
	}
	s.Attempts.finish(totalSum)
	if len(fixSecs) > 0 {
		m := median(fixSecs)
		s.Outcomes.MedianFixSeconds = &m
	}
}

// trendOf is the trendWeeks calendar ISO weeks ending in now's week, oldest
// first, zero-filled where nothing ran. With a since date, weeks that ended
// before it are left out.
func trendOf(byWeek map[string]repoStat, now, since time.Time) []weekStat {
	day := now.UTC().Truncate(24 * time.Hour)
	monday := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	out := []weekStat{}
	for i := trendWeeks - 1; i >= 0; i-- {
		start := monday.AddDate(0, 0, -7*i)
		if !since.IsZero() && !start.AddDate(0, 0, 7).After(since) {
			continue
		}
		wk := isoWeek(start)
		out = append(out, weekStat{wk, byWeek[wk]})
	}
	return out
}

func writeOutcomes(tw *tabwriter.Writer, s statsOut) {
	fmt.Fprintln(tw, "OUTCOMES OF FLAGGED PRS\tPRS")
	for _, r := range []struct {
		name string
		n    int
	}{{outFixed, s.Outcomes.Fixed}, {outStillFlagged, s.Outcomes.StillFlagged}, {outMerged, s.Outcomes.Merged},
		{outClosed, s.Outcomes.Closed}, {outPending, s.Outcomes.Pending}, {outOpen, s.Outcomes.Open}, {outNotFollowed, s.Outcomes.NotFollowed}} {
		fmt.Fprintf(tw, "%s\t%d\n", r.name, r.n)
	}
	if m := s.Outcomes.MedianFixSeconds; m != nil {
		fmt.Fprintf(tw, "median time from first flag to the fixing run\t%s\n", time.Duration(*m*float64(time.Second)).Round(time.Second))
	}
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, "ATTEMPTS TO COME CLEAN\tPRS\tCLEAN #1\tCLEAN #2\tCLEAN #3\tCLEAN #4+\tNEVER YET\tMEAN ATTEMPTS")
	fmt.Fprintf(tw, "all\t%s\n", attemptRow(s.Attempts, false))
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, "AGENT\tPRS\tCLEAN #1\tCLEAN #2\tCLEAN #3+\tNEVER YET\tMEAN ATTEMPTS")
	for _, k := range sortedKeys(s.ByAgent) {
		fmt.Fprintf(tw, "%s\t%s\n", k, attemptRow(s.ByAgent[k], true))
	}
	fmt.Fprintln(tw)
}

func writeTrend(w io.Writer, trend []weekStat) {
	if len(trend) == 0 {
		return
	}
	parts := make([]string, len(trend))
	for i, t := range trend {
		parts[i] = fmt.Sprintf("%s %d/%d/%d", t.Week, t.Runs, t.Flagged, t.Fixed)
	}
	fmt.Fprintf(w, "trend (runs/flagged/fixed per week): %s\n", strings.Join(parts, "  "))
}

// attemptRow is one table row's cells; merge3 folds the 4+ bucket into 3+.
func attemptRow(a attemptStats, merge3 bool) string {
	mean := "-"
	if a.MeanAttempts > 0 {
		mean = fmt.Sprintf("%.2f", a.MeanAttempts)
	}
	if merge3 {
		return fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%s", a.PRs, a.Clean1, a.Clean2, a.Clean3+a.Clean4Plus, a.Never, mean)
	}
	return fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%s", a.PRs, a.Clean1, a.Clean2, a.Clean3, a.Clean4Plus, a.Never, mean)
}

// timelineLine is one run (or one recorded outcome) of a PR's timeline.
type timelineLine struct {
	TS       string         `json:"ts"`
	Kind     string         `json:"kind"` // "run", "observation" or "outcome"
	Attempt  int            `json:"attempt,omitempty"`
	Agent    string         `json:"agent"`
	Head     string         `json:"head,omitempty"`
	Trigger  string         `json:"trigger,omitempty"`
	Verdict  string         `json:"verdict"`
	Tests    map[string]int `json:"tests_by_verdict,omitempty"`
	PRState  string         `json:"pr_state,omitempty"`
	PRClosed string         `json:"pr_closed_at,omitempty"`
}

type timelineOut struct {
	PR       string         `json:"pr"`
	Timeline []timelineLine `json:"timeline"`
	Outcome  string         `json:"outcome"` // an outcome row, or "not flagged"
}

// prTimeline lists one PR's runs and outcome records in time order.
func prTimeline(recs []histRecord, o statsOpts, repo string, pr int) timelineOut {
	repo = canonRepo(repo, o.Owner)
	out := timelineOut{PR: fmt.Sprintf("%s#%d", repo, pr), Timeline: []timelineLine{}, Outcome: outNotFlagged}
	g := groupPRs(filterRecords(recs, o))[prKey{repo, pr}]
	if g == nil {
		return out
	}
	type item struct {
		at time.Time
		l  timelineLine
	}
	var items []item
	nums := attemptNumbers(g.runs)
	for i, r := range g.runs {
		items = append(items, item{r.at, timelineLine{TS: r.TS, Kind: "run", Attempt: nums[i], Agent: agentLabel(r.histRecord),
			Head: r.Head, Trigger: r.Trigger, Verdict: r.Verdict, Tests: r.TestsByVerdict}})
	}
	for _, r := range g.states {
		items = append(items, item{r.at, timelineLine{TS: r.TS, Kind: r.Source, Agent: agentLabel(r.histRecord), Head: r.Head,
			Verdict: r.Verdict, PRState: r.PRState, PRClosed: r.PRClosedAt}})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at.Before(items[j].at) })
	for _, it := range items {
		out.Timeline = append(out.Timeline, it.l)
	}
	if c := classifyOutcome(g); c != "" {
		out.Outcome = c
	}
	return out
}

func writeTimeline(w io.Writer, t timelineOut) {
	fmt.Fprintf(w, "%s\n", t.PR)
	for _, l := range t.Timeline {
		if l.Kind != "run" {
			fmt.Fprintf(w, "%s  %s: %s (last verdict %s) %s\n", l.TS, l.Kind, l.PRState, l.Verdict, l.PRClosed)
			continue
		}
		head := l.Head
		if len(head) > 7 {
			head = head[:7]
		}
		tests := make([]string, 0, len(l.Tests))
		for _, k := range sortedKeys(l.Tests) {
			tests = append(tests, fmt.Sprintf("%s=%d", k, l.Tests[k]))
		}
		trig := l.Trigger
		if trig == "" {
			trig = triggerManual
		}
		fmt.Fprintf(w, "%s  attempt %d  agent %s  head %s  %s  %s  tests: %s\n", l.TS, l.Attempt, l.Agent, head, trig, l.Verdict, strings.Join(tests, " "))
	}
	fmt.Fprintf(w, "outcome: %s\n", t.Outcome)
}
