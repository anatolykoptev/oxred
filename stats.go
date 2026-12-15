// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// The verdict classification, the one place that says which verdicts flag a
// problem with the change. unjudged lists the verdicts that do not: RED is the
// pass, NO_PROD_CHANGE and UNSUPPORTED have nothing oxred can judge,
// INCONCLUSIVE is no finding. toolOutcome lists the verdicts that report the
// tool, not the change (USAGE, ERROR, GH_UNAVAILABLE). Every other verdict in
// exitCodes flags a problem, so a new verdict is "flagged" unless listed here.
// A failed policy rule replaces exactly the unjudged ones (policyReplaces).
var (
	unjudged    = map[string]bool{"RED": true, "NO_PROD_CHANGE": true, "UNSUPPORTED": true, "INCONCLUSIVE": true}
	toolOutcome = map[string]bool{"USAGE": true, "ERROR": true, "GH_UNAVAILABLE": true}
)

func flagsProblem(verdict string) bool {
	_, known := exitCodes[verdict]
	return known && !unjudged[verdict] && !toolOutcome[verdict]
}

type statsOut struct {
	History      string  `json:"history"`
	Since        string  `json:"since,omitempty"`
	Repo         string  `json:"repo,omitempty"`
	Agent        string  `json:"agent,omitempty"`
	SkippedLines int     `json:"skipped_lines,omitempty"`
	Runs         int     `json:"runs"`
	Flagged      int     `json:"flagged_runs"`
	FlaggedPct   float64 `json:"flagged_pct"`
	// PolicyFailures sums the history records' policy_failures counts: the
	// .oxred/policy.toml rules that failed across the filtered runs, on any
	// verdict. Absent when none failed.
	PolicyFailures int            `json:"policy_failures,omitempty"`
	ByVerdict      map[string]int `json:"by_verdict"`
	// ByReason counts the runs that are not RED by reason class (reason.go),
	// each with its kind: environment, caller, tool_limit, tool_bug, unknown
	// (a run recorded before reasons existed) or change. NonVerdicts is the
	// runs of the first five kinds: those that ended without a verdict about
	// the change's tests.
	ByReason    map[string]reasonStat   `json:"by_reason"`
	NonVerdicts int                     `json:"non_verdicts"`
	ByRepo      map[string]repoStat     `json:"by_repo"`
	ByWeek      map[string]repoStat     `json:"by_week"`
	Trend       []weekStat              `json:"trend"` // the last trendWeeks weeks of by_week, oldest first
	PRs         prStats                 `json:"prs"`
	Outcomes    outcomeStats            `json:"outcomes"`
	Attempts    attemptStats            `json:"attempts"`
	ByAgent     map[string]attemptStats `json:"by_agent"`
}

type reasonStat struct {
	Kind string `json:"kind"`
	Runs int    `json:"runs"`
}

// classOfRecord is the reason class of a history row: the recorded one, else
// the one its verdict fixes, else unrecorded (a version 1 ERROR, INCONCLUSIVE
// or HEAD_FAILS). "" for a RED run.
func classOfRecord(r histRecord) string {
	if r.Verdict == "RED" {
		return ""
	}
	if _, ok := classKind[r.ReasonClass]; ok {
		return r.ReasonClass
	}
	if c := verdictClass(r.Verdict); c != "" {
		return c
	}
	return classUnrecorded
}

type repoStat struct {
	Runs    int `json:"runs"`
	Flagged int `json:"flagged"`
	Fixed   int `json:"fixed,omitempty"` // by_week only: PRs whose fixing run fell in the week
}

type weekStat struct {
	Week string `json:"week"`
	repoStat
}

const trendWeeks = 8

// prStats follows each (repo, pr) across its runs in time order.
type prStats struct {
	Distinct       int `json:"distinct"`
	Rerun          int `json:"with_several_runs"`
	EverFlagged    int `json:"ever_flagged"`
	FlaggedThenRed int `json:"flagged_then_red"`
}

func computeStats(recs []histRecord, since time.Time, repo, owner string) statsOut {
	return computeStatsOpts(recs, statsOpts{Since: since, Repo: repo, Owner: owner})
}

func computeStatsOpts(recs []histRecord, o statsOpts) statsOut {
	s := statsOut{ByVerdict: map[string]int{}, ByReason: map[string]reasonStat{}, ByRepo: map[string]repoStat{}, ByWeek: map[string]repoStat{}, ByAgent: map[string]attemptStats{}}
	filtered := filterRecords(recs, o)
	for _, r := range filtered {
		if recordKind(r.histRecord) != recRun { // a state or attempt record is not a run
			continue
		}
		s.Runs++
		s.ByVerdict[r.Verdict]++
		s.PolicyFailures += r.PolicyFailures
		if c := classOfRecord(r.histRecord); c != "" {
			rs := s.ByReason[c]
			rs.Kind = classKind[c]
			rs.Runs++
			s.ByReason[c] = rs
			if nonVerdictKind[rs.Kind] {
				s.NonVerdicts++
			}
		}
		wk := isoWeek(r.at)
		rs, ws := s.ByRepo[r.Repo], s.ByWeek[wk]
		rs.Runs++
		ws.Runs++
		if flagsProblem(r.Verdict) {
			s.Flagged++
			rs.Flagged++
			ws.Flagged++
		}
		s.ByRepo[r.Repo], s.ByWeek[wk] = rs, ws
	}
	if s.Runs > 0 {
		s.FlaggedPct = float64(s.Flagged) * 100 / float64(s.Runs)
	}
	followPRs(&s, groupPRs(filtered))
	s.Trend = trendOf(s.ByWeek, o.now(), o.Since)
	return s
}

func writeStats(w io.Writer, s statsOut) {
	fmt.Fprintf(w, "history: %s\n", s.History)
	if s.SkippedLines > 0 {
		fmt.Fprintf(w, "skipped %d unreadable lines\n", s.SkippedLines)
	}
	fmt.Fprintf(w, "runs: %d   flagged a problem: %d (%.1f%%)\n", s.Runs, s.Flagged, s.FlaggedPct)
	if s.PolicyFailures > 0 {
		fmt.Fprintf(w, "policy failures: %d (.oxred/policy.toml rules that failed)\n", s.PolicyFailures)
	}
	fmt.Fprintf(w, "PRs: %d seen, %d with several runs, %d flagged at least once, %d went from flagged to RED in a later run\n",
		s.PRs.Distinct, s.PRs.Rerun, s.PRs.EverFlagged, s.PRs.FlaggedThenRed)
	writeTrend(w, s.Trend)
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	writeOutcomes(tw, s)
	writeReasons(tw, s)
	fmt.Fprintln(tw, "VERDICT\tRUNS\tFLAGS")
	vs := sortedKeys(s.ByVerdict)
	sort.SliceStable(vs, func(i, j int) bool { return s.ByVerdict[vs[i]] > s.ByVerdict[vs[j]] })
	for _, v := range vs {
		mark := ""
		if flagsProblem(v) {
			mark = "yes"
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\n", v, s.ByVerdict[v], mark)
	}
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, "REPO\tRUNS\tFLAGGED")
	for _, k := range sortedKeys(s.ByRepo) {
		fmt.Fprintf(tw, "%s\t%d\t%d\n", k, s.ByRepo[k].Runs, s.ByRepo[k].Flagged)
	}
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, "WEEK\tRUNS\tFLAGGED\tFIXED")
	for _, k := range sortedKeys(s.ByWeek) {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\n", k, s.ByWeek[k].Runs, s.ByWeek[k].Flagged, s.ByWeek[k].Fixed)
	}
	tw.Flush()
}

// writeReasons prints the runs that are not RED by reason, environment first,
// so a run the caller can fix is not read as a limit of oxred.
func writeReasons(tw io.Writer, s statsOut) {
	if len(s.ByReason) == 0 {
		return
	}
	fmt.Fprintf(tw, "WITHOUT A VERDICT ON THE CHANGE: %d runs\n", s.NonVerdicts)
	fmt.Fprintln(tw, "REASON\tKIND\tRUNS")
	rank := map[string]int{}
	for i, k := range kindOrder {
		rank[k] = i
	}
	cs := sortedKeys(s.ByReason)
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := s.ByReason[cs[i]], s.ByReason[cs[j]]
		if rank[a.Kind] != rank[b.Kind] {
			return rank[a.Kind] < rank[b.Kind]
		}
		return a.Runs > b.Runs
	})
	for _, c := range cs {
		fmt.Fprintf(tw, "%s\t%s\t%d\n", c, s.ByReason[c].Kind, s.ByReason[c].Runs)
	}
	fmt.Fprintln(tw)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// statsMain implements `oxred stats`.
func statsMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oxred stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hist := fs.String("history", "", "history file (default: $OXRED_HISTORY, else the OS state directory)")
	since := fs.String("since", "", "only runs on or after this date (YYYY-MM-DD or RFC 3339)")
	repo := fs.String("repo", "", "only this repo (owner/name; a bare name takes the --import-owner owner)")
	owner := fs.String("import-owner", "", "owner for bare repo names (required with --import; without --import, --repo and older records default to this directory's origin owner)")
	agent := fs.String("agent", "", "only PRs written by this agent (the --agent of the runs; \"unspecified\" for runs without one)")
	prFlag := fs.String("pr", "", "print the timeline of one PR, owner/name#N, instead of the totals")
	asJSON := fs.Bool("json", false, "print JSON")
	imp := fs.String("import", "", "backfill the history from the summary JSON files in this directory, then print the stats")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitCodes["USAGE"]
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "oxred stats: unexpected argument", fs.Arg(0))
		return exitCodes["USAGE"]
	}
	if *imp != "" && *owner == "" {
		fmt.Fprintln(stderr, "oxred stats: --import needs --import-owner OWNER (the owner of the repos named in the summaries)")
		return exitCodes["USAGE"]
	}
	var sinceT time.Time
	if *since != "" {
		t, err := time.Parse("2006-01-02", *since)
		if err != nil {
			t, err = time.Parse(time.RFC3339Nano, *since)
		}
		if err != nil {
			fmt.Fprintf(stderr, "oxred stats: --since %q: use YYYY-MM-DD or RFC 3339\n", *since)
			return exitCodes["USAGE"]
		}
		sinceT = t
	}
	path, err := historyPath(*hist)
	if err != nil {
		fmt.Fprintln(stderr, "oxred stats:", err)
		return exitCodes["ERROR"]
	}
	if *owner == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if r := repoName(ctx, "."); strings.Contains(r, "/") {
			*owner = strings.SplitN(r, "/", 2)[0]
		}
		cancel()
	}
	if *imp != "" {
		added, skipped, dup, err := importSummaries(*imp, path, *owner)
		if err != nil {
			fmt.Fprintln(stderr, "oxred stats: import:", err)
			return exitCodes["ERROR"]
		}
		fmt.Fprintf(stderr, "oxred stats: imported %d runs into %s as owner %q (%d duplicates, %d files not an oxred summary)\n", added, path, *owner, dup, skipped)
	}
	recs, bad, err := readHistory(path)
	if err != nil {
		fmt.Fprintln(stderr, "oxred stats:", err)
		return exitCodes["ERROR"]
	}
	opts := statsOpts{Since: sinceT, Repo: *repo, Owner: *owner, Agent: *agent}
	if *prFlag != "" {
		r, n, ok := parsePRRef(*prFlag)
		if !ok {
			fmt.Fprintf(stderr, "oxred stats: --pr %q: use owner/name#N\n", *prFlag)
			return exitCodes["USAGE"]
		}
		t := prTimeline(recs, opts, r, n)
		if *asJSON {
			b, err := marshalReport(t)
			if err != nil {
				fmt.Fprintln(stderr, "oxred stats:", err)
				return exitCodes["ERROR"]
			}
			fmt.Fprintln(stdout, string(b))
		} else {
			writeTimeline(stdout, t)
		}
		return 0
	}
	s := computeStatsOpts(recs, opts)
	s.History, s.Repo, s.Agent, s.SkippedLines = path, *repo, *agent, bad
	if *since != "" {
		s.Since = *since
	}
	if *asJSON {
		b, err := marshalReport(s)
		if err != nil {
			fmt.Fprintln(stderr, "oxred stats:", err)
			return exitCodes["ERROR"]
		}
		fmt.Fprintln(stdout, string(b))
	} else {
		writeStats(stdout, s)
	}
	return 0
}

var prRef = regexp.MustCompile(`^(.+)#(\d+)$`)

// parsePRRef splits owner/name#N.
func parsePRRef(s string) (repo string, pr int, ok bool) {
	m := prRef.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return m[1], n, true
}

var summaryName = regexp.MustCompile(`^(.+)-(\d+)\.json$`)

// importSummaries appends one record per oxred summary file in dir (the
// `--json` output) to the history, skipping runs already there: the key is
// (repo, pr, head SHA) with the repo taken through canonRepo. The repo and PR
// come from the file name `<repo>-<pr>.json` (the summary holds only a
// checkout path), a bare name gets owner, the time is the file's modification
// time, the version is "import". Summaries written under the tool's earlier
// name "red-check" are accepted. The dedup check and the appends run under the
// history lock, so overlapping imports cannot both add the same run.
func importSummaries(dir, path, owner string) (added, skipped, dup int, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, 0, err
	}
	type item struct {
		h  histRecord
		at time.Time
	}
	var items []item
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		var rep report
		if rerr != nil || json.Unmarshal(b, &rep) != nil || (rep.Tool != "oxred" && rep.Tool != "red-check") || rep.Verdict == "" {
			skipped++
			continue
		}
		fi, rerr := e.Info()
		if rerr != nil {
			skipped++
			continue
		}
		h := recordOf(&rep)
		h.Source, h.Version = "import", "import"
		h.TS = fi.ModTime().UTC().Format(time.RFC3339Nano)
		if m := summaryName.FindStringSubmatch(e.Name()); m != nil {
			h.Repo = canonRepo(m[1], owner)
			h.PR, _ = strconv.Atoi(m[2])
		} else {
			h.Repo = canonRepo(filepath.Base(rep.Repo), owner)
		}
		items = append(items, item{h, fi.ModTime()})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at.Before(items[j].at) })
	err = withHistory(path, func(f *os.File) error {
		existing, _, err := readHistory(path)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, h := range existing {
			if recordKind(h) != recRun {
				continue // only a run hides a summary: a state or attempt record must not
			}
			seen[importKey(h, owner)] = true
		}
		for _, it := range items {
			k := importKey(it.h, owner)
			if seen[k] {
				dup++
				continue
			}
			seen[k] = true
			if err := appendRecord(f, it.h); err != nil {
				return err
			}
			added++
		}
		return nil
	})
	return added, skipped, dup, err
}

// importKey identifies a run for backfill dedup. A run with no head SHA (it
// failed before resolving one) falls back to its timestamp.
func importKey(h histRecord, owner string) string {
	head := h.Head
	if head == "" {
		head = "ts:" + h.TS
	}
	return canonRepo(h.Repo, owner) + "\x00" + strconv.Itoa(h.PR) + "\x00" + head
}
