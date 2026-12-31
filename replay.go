// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"path/filepath"
	"strings"
)

// Replaying a stored argv (`oxred recheck`). The history keeps each run's argv
// verbatim; replay rebuilds it from the parsed flags so that nothing the
// recheck sets can be swallowed, misplaced or resolved against the wrong
// directory.

// argClass says what a run flag's stored value means on replay. Every
// registered run flag must have one (TestEveryRunFlagHasAReplayClass): a new
// flag forces its author to decide whether its value may sit in the history.
type argClass int

const (
	// argVerbatim: stored and replayed as given. The value is not a secret.
	argVerbatim argClass = iota + 1
	// argReplaced: dropped from the stored argv; recheck sets it itself.
	argReplaced
	// argPath: a path resolved against the run's cwd on replay.
	argPath
	// argLink: NAME[=SRC], SRC resolved against the cwd.
	argLink
)

var runFlagClass = map[string]argClass{
	"repo": argReplaced, "pr": argReplaced, "base": argReplaced, "head": argReplaced, "title": argReplaced,
	"json": argReplaced, "history": argReplaced, "no-history": argReplaced,
	// --publish is the caller's post-run copy target, not part of the run:
	// recheck drops it and keeps the history check to its own paths.
	"publish": argReplaced, "progress-jsonl": argReplaced,
	"prod": argVerbatim, "link": argLink, "holdout": argPath, "exempt": argVerbatim,
	// --python stays verbatim: oxred resolves a relative interpreter inside the
	// clone (where it rewrites editable installs), so rebasing it onto the
	// caller's cwd would run the tests against the caller's virtualenv.
	"vitest-arg": argVerbatim, "python": argVerbatim, "go-tags": argVerbatim,
	"js-root": argVerbatim, "timeout": argVerbatim, "max-mutants": argVerbatim,
	"fail-on": argVerbatim, "no-p2p": argVerbatim, "no-coverage": argVerbatim,
	"no-line-mutants": argVerbatim, "loopback-port": argVerbatim, "no-sandbox": argVerbatim,
	"agent": argVerbatim, "keep": argVerbatim,
}

func absAgainst(cwd, p string) string {
	if p == "" || cwd == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(cwd, p)
}

func resolveArg(c argClass, cwd, v string) string {
	switch c {
	case argPath:
		return absAgainst(cwd, v)
	case argLink:
		if name, src, ok := strings.Cut(v, "="); ok {
			return name + "=" + absAgainst(cwd, src)
		}
	}
	return v
}

// rerunArgs rebuilds a stored argv for a re-run. Replaced flags are dropped
// and set again from the plan: the checkout, the history file, a summary to
// stdout (never over the original run's file), recording on, and the base and
// head recheck resolved (a stored --pr is not replayed, so the run does no
// second GitHub lookup). cwd-relative values resolve against the stored cwd.
// Everything from a `--` on is dropped: oxred takes no positional argument,
// and the overrides must not land behind the terminator.
func rerunArgs(stored []string, cwd, repoDir, histPath, base, head string) []string {
	var o options
	var fv runFlagVals
	fs := newRunFlagSet(&o, &fv, io.Discard)
	var out []string
	for i := 0; i < len(stored); i++ {
		tok := stored[i]
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(tok, "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			out = append(out, tok)
			continue
		}
		isBool := false
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
			isBool = b.IsBoolFlag()
		}
		if !hasVal && !isBool && i+1 < len(stored) {
			i++
			val, hasVal = stored[i], true
		}
		class := runFlagClass[name]
		if class == argReplaced {
			continue
		}
		if isBool && !hasVal {
			out = append(out, "--"+name)
			continue
		}
		out = append(out, "--"+name+"="+resolveArg(class, cwd, val))
	}
	return append(out, "--repo="+repoDir, "--history="+histPath, "--no-history=false", "--json=", "--base="+base, "--head="+head)
}
