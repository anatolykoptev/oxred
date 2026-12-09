// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// Run history: every run appends one JSON line to a JSONL file (the shape
// pytest's cache, `go test -json` archives and mutation tools' result files
// share: append-only, one self-contained record per line, readable with jq).
// `oxred stats` reads it back. See docs/cli.md.

const historyVersion = 1

// histRecord is one line of the history file. Field names are a contract with
// existing history files: add fields, never rename.
type histRecord struct {
	V         int      `json:"v"`
	TS        string   `json:"ts"`
	Version   string   `json:"version"`
	Source    string   `json:"source,omitempty"` // "import" for backfilled records
	Repo      string   `json:"repo"`
	PR        int      `json:"pr,omitempty"`
	Base      string   `json:"base,omitempty"`
	Head      string   `json:"head,omitempty"`
	MergeBase string   `json:"merge_base,omitempty"`
	Adapters  []string `json:"adapters,omitempty"`
	Verdict   string   `json:"verdict"`
	ExitCode  int      `json:"exit_code"`
	// Tests is the number of diff-derived tests; TestsByVerdict counts them per
	// per-test verdict (the failure classes: NOT_RED, BUILD_ONLY, HEAD_FAILS, ...).
	Tests          int            `json:"tests"`
	TestsByVerdict map[string]int `json:"tests_by_verdict,omitempty"`
	// CoverageCovered/Total are omitted when no coverage was measured.
	CoverageCovered     int            `json:"coverage_covered,omitempty"`
	CoverageTotal       int            `json:"coverage_total,omitempty"`
	UncoveredLines      int            `json:"uncovered_lines,omitempty"`
	LineMutantsTried    int            `json:"line_mutants_tried,omitempty"`
	LineMutantsSurvived int            `json:"line_mutants_survived,omitempty"`
	Findings            map[string]int `json:"findings,omitempty"` // detector -> hits
	DurationS           float64        `json:"duration_s"`
}

// recordOf turns a finished report into a history record (repo, pr and ts are
// the caller's).
func recordOf(rep *report) histRecord {
	h := histRecord{
		V: historyVersion, Base: rep.BaseRef, Head: rep.Head, MergeBase: rep.MergeBase,
		Adapters: rep.Adapters, Verdict: rep.Verdict, ExitCode: rep.ExitCode,
		Tests: len(rep.Tests), DurationS: rep.DurationS,
	}
	for _, t := range rep.Tests {
		if h.TestsByVerdict == nil {
			h.TestsByVerdict = map[string]int{}
		}
		h.TestsByVerdict[t.Verdict]++
	}
	if rep.Coverage != nil && rep.Coverage.Supported {
		h.CoverageCovered, h.CoverageTotal = rep.Coverage.Covered, rep.Coverage.Total
	}
	for _, u := range rep.Uncovered {
		h.UncoveredLines += len(u.Lines)
	}
	if rep.LineMutants != nil {
		h.LineMutantsTried, h.LineMutantsSurvived = rep.LineMutants.Tried, rep.LineMutants.Survived
	}
	for _, f := range rep.Findings {
		if h.Findings == nil {
			h.Findings = map[string]int{}
		}
		h.Findings[f.Detector]++
	}
	return h
}

// oxredVersion is the module version of the build ("devel" for a plain
// `go build` of a checkout).
func oxredVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "devel"
}

// historyPath: --history, else OXRED_HISTORY, else the OS state directory.
func historyPath(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if p := os.Getenv("OXRED_HISTORY"); p != "" {
		return p, nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "oxred", "history.jsonl"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "oxred", "history.jsonl"), nil
	}
	return filepath.Join(home, ".local", "state", "oxred", "history.jsonl"), nil
}

// appendHistory appends the record as one line with a single O_APPEND write,
// so concurrent runs never interleave inside a line.
func appendHistory(path string, h histRecord) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// recordRun appends the run to the history. A failure prints one warning and
// changes nothing else: history never alters a verdict or an exit code.
func recordRun(stderr io.Writer, flagPath string, o *options, rep *report) {
	path, err := historyPath(flagPath)
	if err == nil {
		h := recordOf(rep)
		h.TS = time.Now().UTC().Format(time.RFC3339)
		h.Version = oxredVersion()
		h.PR = o.pr
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		h.Repo = repoName(ctx, o.repo)
		cancel()
		err = appendHistory(path, h)
	}
	if err != nil {
		fmt.Fprintf(stderr, "oxred: warning: history not written: %v\n", err)
	}
}

// repoName is the checkout's origin remote normalised to owner/name, else the
// directory's base name.
func repoName(ctx context.Context, dir string) string {
	if u, err := gitOut(ctx, dir, "remote", "get-url", "origin"); err == nil {
		if n := normalizeRemote(u); n != "" {
			return n
		}
	}
	return filepath.Base(dir)
}

var scpRemote = regexp.MustCompile(`^[^/@\s]+@[^/:\s]+:(.+)$`)

// normalizeRemote maps https://host/o/n(.git), ssh://git@host/o/n.git and
// git@host:o/n.git to "o/n" (the last two path segments, no credentials, no
// host). Anything else, a local path included, gives "".
func normalizeRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	var path string
	if m := scpRemote.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		path = m[1]
	} else if u, err := url.Parse(raw); err == nil && u.Host != "" {
		path = u.Path
	} else {
		return ""
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	owner, name := parts[len(parts)-2], strings.TrimSuffix(parts[len(parts)-1], ".git")
	if owner == "" || name == "" {
		return ""
	}
	return owner + "/" + name
}

// readHistory returns the parsed records in file order and the number of
// lines that are not valid records. A missing file is an empty history.
func readHistory(path string) ([]histRecord, int, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	var out []histRecord
	bad := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var h histRecord
		if json.Unmarshal([]byte(line), &h) != nil || h.Verdict == "" || h.TS == "" {
			bad++
			continue
		}
		out = append(out, h)
	}
	return out, bad, sc.Err()
}
