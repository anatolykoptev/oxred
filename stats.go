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

// notFlagging lists the verdicts that do not flag a problem with the change:
// RED is the pass, NO_PROD_CHANGE and UNSUPPORTED have nothing oxred can
// judge, INCONCLUSIVE is no finding, USAGE and ERROR are tool outcomes. Every
// other verdict in exitCodes flags one. flagsProblem derives from this and the
// exitCodes table, so a new verdict is "flagged" unless listed here.
var notFlagging = map[string]bool{
	"RED": true, "NO_PROD_CHANGE": true, "UNSUPPORTED": true, "INCONCLUSIVE": true,
	"USAGE": true, "ERROR": true,
}

func flagsProblem(verdict string) bool {
	_, known := exitCodes[verdict]
	return known && !notFlagging[verdict]
}

type statsOut struct {
	History      string              `json:"history"`
	Since        string              `json:"since,omitempty"`
	Repo         string              `json:"repo,omitempty"`
	SkippedLines int                 `json:"skipped_lines,omitempty"`
	Runs         int                 `json:"runs"`
	Flagged      int                 `json:"flagged_runs"`
	FlaggedPct   float64             `json:"flagged_pct"`
	ByVerdict    map[string]int      `json:"by_verdict"`
	ByRepo       map[string]repoStat `json:"by_repo"`
	ByWeek       map[string]repoStat `json:"by_week"`
	PRs          prStats             `json:"prs"`
}

type repoStat struct {
	Runs    int `json:"runs"`
	Flagged int `json:"flagged"`
}

// prStats follows each (repo, pr) across its runs in time order.
type prStats struct {
	Distinct       int `json:"distinct"`
	Rerun          int `json:"with_several_runs"`
	EverFlagged    int `json:"ever_flagged"`
	FlaggedThenRed int `json:"flagged_then_red"`
}

func computeStats(recs []histRecord, since time.Time, repo, owner string) statsOut {
	s := statsOut{ByVerdict: map[string]int{}, ByRepo: map[string]repoStat{}, ByWeek: map[string]repoStat{}}
	type key struct {
		repo string
		pr   int
	}
	type timed struct {
		histRecord
		at time.Time
	}
	seq := map[key][]timed{}
	want := canonRepo(repo, owner)
	for _, h := range recs {
		ts, err := time.Parse(time.RFC3339Nano, h.TS)
		if err != nil || ts.Before(since) {
			continue
		}
		h.Repo = canonRepo(h.Repo, owner)
		if want != "" && h.Repo != want {
			continue
		}
		fl := flagsProblem(h.Verdict)
		s.Runs++
		s.ByVerdict[h.Verdict]++
		y, w := ts.UTC().ISOWeek()
		wk := fmt.Sprintf("%d-W%02d", y, w)
		rs, ws := s.ByRepo[h.Repo], s.ByWeek[wk]
		rs.Runs++
		ws.Runs++
		if fl {
			s.Flagged++
			rs.Flagged++
			ws.Flagged++
		}
		s.ByRepo[h.Repo], s.ByWeek[wk] = rs, ws
		if h.PR > 0 {
			k := key{h.Repo, h.PR}
			seq[k] = append(seq[k], timed{h, ts})
		}
	}
	if s.Runs > 0 {
		s.FlaggedPct = float64(s.Flagged) * 100 / float64(s.Runs)
	}
	for _, rs := range seq {
		sort.SliceStable(rs, func(i, j int) bool { return rs[i].at.Before(rs[j].at) })
		s.PRs.Distinct++
		if len(rs) > 1 {
			s.PRs.Rerun++
		}
		flagged := false
		for _, h := range rs {
			if flagged && h.Verdict == "RED" {
				s.PRs.FlaggedThenRed++
				break
			}
			flagged = flagged || flagsProblem(h.Verdict)
		}
		for _, h := range rs {
			if flagsProblem(h.Verdict) {
				s.PRs.EverFlagged++
				break
			}
		}
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func writeStats(w io.Writer, s statsOut) {
	fmt.Fprintf(w, "history: %s\n", s.History)
	if s.SkippedLines > 0 {
		fmt.Fprintf(w, "skipped %d unreadable lines\n", s.SkippedLines)
	}
	fmt.Fprintf(w, "runs: %d   flagged a problem: %d (%.1f%%)\n", s.Runs, s.Flagged, s.FlaggedPct)
	fmt.Fprintf(w, "PRs: %d seen, %d with several runs, %d flagged at least once, %d went from flagged to RED in a later run\n\n",
		s.PRs.Distinct, s.PRs.Rerun, s.PRs.EverFlagged, s.PRs.FlaggedThenRed)
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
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
	fmt.Fprintln(tw, "WEEK\tRUNS\tFLAGGED")
	for _, k := range sortedKeys(s.ByWeek) {
		fmt.Fprintf(tw, "%s\t%d\t%d\n", k, s.ByWeek[k].Runs, s.ByWeek[k].Flagged)
	}
	tw.Flush()
}

// statsMain implements `oxred stats`.
func statsMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oxred stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hist := fs.String("history", "", "history file (default: $OXRED_HISTORY, else the OS state directory)")
	since := fs.String("since", "", "only runs on or after this date (YYYY-MM-DD or RFC 3339)")
	repo := fs.String("repo", "", "only this repo (owner/name; a bare name takes the --import-owner owner)")
	owner := fs.String("import-owner", "", "owner for bare repo names (imports, older records, --repo); default: the owner of this directory's origin remote")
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
	s := computeStats(recs, sinceT, *repo, *owner)
	s.History, s.Repo, s.SkippedLines = path, *repo, bad
	if *since != "" {
		s.Since = *since
	}
	if *asJSON {
		b, _ := json.MarshalIndent(s, "", "  ")
		fmt.Fprintln(stdout, string(b))
	} else {
		writeStats(stdout, s)
	}
	return 0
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
