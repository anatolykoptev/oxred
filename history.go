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
	"syscall"
	"time"
)

// Run history: every run appends one JSON line to a JSONL file (the shape
// pytest's cache, `go test -json` archives and mutation tools' result files
// share: append-only, one self-contained record per line, readable with jq).
// `oxred stats` reads it back. See docs/cli.md.

const historyVersion = 2 // 2: reason_class and reason on every non-RED run; version 1 rows are read as before

// histRecord is one line of the history file. Field names are a contract with
// existing history files: add fields, never rename.
type histRecord struct {
	V         int      `json:"v"`
	TS        string   `json:"ts"`
	Version   string   `json:"version"`
	Source    string   `json:"source,omitempty"` // "import" for backfilled records, "outcome" for recheck outcomes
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
	CoverageCovered     int `json:"coverage_covered,omitempty"`
	CoverageTotal       int `json:"coverage_total,omitempty"`
	UncoveredLines      int `json:"uncovered_lines,omitempty"`
	LineMutantsTried    int `json:"line_mutants_tried,omitempty"`
	LineMutantsSurvived int `json:"line_mutants_survived,omitempty"`
	// PolicyFailures counts the .oxred/policy.toml rules that failed; absent
	// when the policy stage did not run or every rule passed. `oxred stats`
	// sums it so policy failures are countable even on a kept verdict.
	PolicyFailures int            `json:"policy_failures,omitempty"`
	Findings       map[string]int `json:"findings,omitempty"` // detector -> hits
	DurationS      float64        `json:"duration_s"`
	// ReasonClass and Reason say why a run that is not RED ended as it did: a
	// stable class (reason.go) and oxred's own short message (one line, no
	// home paths). Reason is a reasonText: free text of a report cannot be
	// assigned to it. Absent on RED runs and on version 1 rows.
	ReasonClass string     `json:"reason_class,omitempty"`
	Reason      reasonText `json:"reason,omitempty"`
	// RepoDir and Args let `oxred recheck` re-run the same check later: the
	// absolute checkout path and the run's argv after the binary name, verbatim.
	// Args holds no secret: oxred has no secret-bearing flag (a test over the
	// flag set keeps it so). Records written before these fields existed have no
	// Args and cannot be re-run.
	// Cwd is the working directory of the run: relative flag values (--holdout)
	// resolve against it on replay.
	RepoDir string   `json:"repo_dir,omitempty"`
	Cwd     string   `json:"cwd,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Trigger is "manual" for a run someone started and "recheck" for one
	// `oxred recheck` started; PrevHead is the head of the run it follows.
	Trigger  string `json:"trigger,omitempty"`
	PrevHead string `json:"prev_head,omitempty"`
	// Agent names who wrote the PR (--agent); free text, empty when not given.
	Agent string `json:"agent,omitempty"`
	// PRState ("open", "merged" or "closed"), Head and PRClosedAt are set on the
	// state records `recheck` appends: Source "observation" for what GitHub
	// reported on a lookup, Source "outcome" for a merged or closed PR whose head
	// did not move. Verdict is then the last conclusive run's verdict.
	PRState    string `json:"pr_state,omitempty"`
	PRClosedAt string `json:"pr_closed_at,omitempty"`
}

const (
	sourceOutcome  = "outcome"
	sourceObserved = "observation"
	triggerManual  = "manual"
	triggerRecheck = "recheck"
)

// recordOf turns a finished report into a history record (repo, pr and ts are
// the caller's).
func recordOf(rep *report) histRecord {
	h := histRecord{
		V: historyVersion, Base: rep.BaseRef, Head: rep.Head, MergeBase: rep.MergeBase,
		Adapters: rep.Adapters, Verdict: rep.Verdict, ExitCode: rep.ExitCode,
		Tests: len(rep.Tests), DurationS: rep.DurationS,
	}
	h.ReasonClass, h.Reason = reasonOf(rep)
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
	h.PolicyFailures = len(rep.policyFailed())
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

// withHistory opens the history file for appending under an exclusive
// advisory flock and runs fn. The lock serialises writers (runs and imports)
// so a tail repair and the append after it are one step.
func withHistory(path string, fn func(f *os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn(f)
}

// appendRecord writes the record as one line with a single write. A file
// that does not end in a newline (an earlier write cut short by a full disk)
// gets one first, in the same write, so the new record starts its own line;
// the cut-off fragment stays a line of its own that the reader counts as
// skipped.
func appendRecord(f *os.File, h histRecord) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], fi.Size()-1); err == nil && last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	_, err = f.Write(b)
	return err
}

func appendHistory(path string, h histRecord) error {
	return withHistory(path, func(f *os.File) error { return appendRecord(f, h) })
}

// samePath reports whether two paths name the same file, existing or not:
// the same inode, or the same name once every symlink in both paths is
// resolved -- including a dangling last component, whose target need not
// exist yet.
func samePath(a, b string) bool {
	if sa, ea := os.Stat(a); ea == nil {
		if sb, eb := os.Stat(b); eb == nil {
			return os.SameFile(sa, sb)
		}
	}
	return resolveLinks(a) == resolveLinks(b)
}

// maxLinkHops bounds the symlinks followed by resolveLinks (a cycle stops
// there); the kernel's own limit is of the same order.
const maxLinkHops = 40

// resolveLinks is realpath for a path whose tail may not exist yet. It walks
// the components in order, as the kernel does: a symlink (a dangling one
// too) is expanded in place before the next component is applied, so ".."
// after a link follows the link's target, and a relative target is read
// against the directory that holds the link. The components below the first
// one that does not exist are kept as written, since an absent directory
// holds no links. A symlink cycle stops the walk where it is.
func resolveLinks(p string) string {
	raw := p
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return p
		}
		p = wd + string(filepath.Separator) + p // not Join: it would clean ".." away before the walk
	}
	root := filepath.VolumeName(p) + string(filepath.Separator)
	cur := root
	pending := strings.Split(p[len(filepath.VolumeName(p)):], string(filepath.Separator))
	hops := 0
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur) // cur holds no links, so the lexical parent is the real one
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if err != nil { // absent: nothing below it can be a link
			return filepath.Join(append([]string{next}, pending...)...)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			if len(pending) > 0 && !fi.IsDir() {
				// A component that is not the last and not a directory cannot
				// be walked through: the kernel answers ENOTDIR, so this path
				// names nothing. The raw input can never resolve to the same
				// file as another path (short of a string-equal one).
				return raw
			}
			cur = next
			continue
		}
		hops++
		tgt, err := os.Readlink(next)
		if hops > maxLinkHops || err != nil {
			return filepath.Join(append([]string{next}, pending...)...)
		}
		if filepath.IsAbs(tgt) {
			cur = root
		}
		pending = append(strings.Split(tgt, string(filepath.Separator)), pending...)
	}
	return cur
}

// canonRepo is the one repo identity used for import dedup, grouping and
// filtering: lower-case owner/name. A bare name takes defaultOwner when there
// is one (the importer's --import-owner), otherwise stays bare.
func canonRepo(repo, defaultOwner string) string {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if repo != "" && !strings.Contains(repo, "/") && defaultOwner != "" {
		return strings.ToLower(defaultOwner) + "/" + repo
	}
	return repo
}

// recordRun appends the run to the history. A failure prints one warning and
// changes nothing else: history never alters a verdict or an exit code.
func recordRun(stderr io.Writer, flagPath string, o *options, rep *report) {
	path, err := historyPath(flagPath)
	if err == nil {
		h := recordOf(rep)
		h.TS = time.Now().UTC().Format(time.RFC3339Nano)
		h.Version = oxredVersion()
		h.PR = o.pr
		h.RepoDir, h.Cwd, h.Args, h.Agent, h.PrevHead = o.repo, o.cwd, o.args, o.agent, o.prevHead
		h.Trigger = triggerManual
		if o.trigger != "" {
			h.Trigger = o.trigger
		}
		if o.recordRepo != "" { // a re-run records the identity recheck planned it under
			h.Repo, h.PR = o.recordRepo, o.recordPR
		} else if o.prRepo != "" { // the repo gh resolved the PR against, not the checkout's origin
			h.Repo = canonRepo(o.prRepo, "")
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			h.Repo = repoName(ctx, o.repo)
			cancel()
		}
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
		if json.Unmarshal([]byte(line), &h) != nil || h.Verdict == "" {
			bad++
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, h.TS); err != nil {
			bad++
			continue
		}
		out = append(out, h)
	}
	return out, bad, sc.Err()
}
