// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Why a run ended as it did, in a form the history and `oxred stats` can
// count. A run's verdict says what oxred concluded; the reason class says what
// the conclusion rests on, so a run with no verdict about the change (ERROR,
// UNSUPPORTED, INCONCLUSIVE, and a HEAD_FAILS that is really a broken
// environment) can be told apart: the caller's environment, a limit of oxred,
// or a defect of oxred. The classes are a stable contract with history files:
// add classes, never rename.
const (
	classEnvSetup        = "env_setup"              // the environment lacks what the run needs (no node_modules link, a missing interpreter module, an unreachable PR or commit)
	classToolUnsupported = "tool_unsupported_tests" // the change adds tests oxred cannot address
	classRevertBuild     = "revert_build"           // no revert variant builds, so no test could be judged
	classHeadTestsFail   = "head_tests_fail"        // a diff-derived test fails or flakes at head
	classHeadBuildError  = "head_build_error"       // head does not build, collect or set up (no test ran), and it is not a recognised environment gap
	classCanceled        = "canceled"               // the run was cut short (a signal, a deadline)
	classInternal        = "internal"               // oxred failed with an error of its own
	classJudged          = "judged"                 // oxred judged the change's tests: the verdict is the finding
	classNothingToJudge  = "nothing_to_judge"       // the diff has no test or no production change to judge
	classUsage           = "usage"                  // bad arguments (never recorded in the history)
	// classUnrecorded: a history row written before the reason was recorded
	// whose verdict does not fix the class. Only stats uses it.
	classUnrecorded = "unrecorded"
)

// classKind groups the classes for `oxred stats`: environment (the caller can
// fix it), caller (the caller stopped the run), tool_limit (oxred's own
// limit), tool_bug (oxred failed), change (the verdict is about the change),
// none (nothing to judge), unknown (a legacy row).
var classKind = map[string]string{
	classEnvSetup:        "environment",
	classCanceled:        "caller",
	classUsage:           "caller",
	classToolUnsupported: "tool_limit",
	classRevertBuild:     "tool_limit",
	classInternal:        "tool_bug",
	classHeadTestsFail:   "change",
	classHeadBuildError:  "change",
	classJudged:          "change",
	classNothingToJudge:  "none",
	classUnrecorded:      "unknown",
}

// kindOrder is the order the kinds print in; the ones that are not a verdict
// on the change come first.
var kindOrder = []string{"environment", "caller", "tool_limit", "tool_bug", "unknown", "change", "none"}

// nonVerdictKind: the kinds whose runs ended without a verdict about the
// change's tests.
var nonVerdictKind = map[string]bool{"environment": true, "caller": true, "tool_limit": true, "tool_bug": true, "unknown": true}

// verdictClass is the class a verdict fixes by itself, "" when it does not
// (the class then rests on more evidence: ERROR, INCONCLUSIVE, HEAD_FAILS).
// RED has none: a RED run has no reason to record.
func verdictClass(verdict string) string {
	switch verdict {
	case "UNSUPPORTED":
		return classToolUnsupported
	case "NOT_RED", "PARTIAL", "BUILD_ONLY", "HOLDOUT_FAILS", "REGRESSION", "FLAGGED", "POLICY_FAIL":
		return classJudged
	case "NO_TESTS", "NO_PROD_CHANGE":
		return classNothingToJudge
	case "GH_UNAVAILABLE":
		return classEnvSetup
	case "USAGE":
		return classUsage
	}
	return ""
}

// classFor is the reason class of a finished report, from typed evidence
// only: the verdict, which tests ended INCONCLUSIVE on an environment gap, and
// how the failing tests failed at head. It never reads a reason string.
func (rep *report) classFor(verdict string) string {
	if verdict == "RED" {
		return ""
	}
	if c := verdictClass(verdict); c != "" {
		return c
	}
	switch verdict {
	case "INCONCLUSIVE":
		for _, t := range rep.Tests {
			if t.env && !t.Exempt { // an exempt test does not decide the verdict
				return classEnvSetup
			}
		}
		return classRevertBuild
	case "HEAD_FAILS":
		for _, t := range rep.Tests {
			if t.Verdict != vHeadFails && t.Verdict != vFlaky {
				continue
			}
			for _, h := range t.Head {
				if h.O == oFail {
					return classHeadTestsFail
				}
			}
			if t.Verdict == vFlaky {
				return classHeadTestsFail
			}
		}
		return classHeadBuildError
	case "ERROR":
		return classInternal
	}
	return classInternal
}

// envError marks an error that comes from the caller's environment (an
// unreachable PR or commit, a --link source that is not there): the run ends
// ERROR with class env_setup, not internal.
type envError struct{ msg string }

func (e *envError) Error() string { return e.msg }

// errorClass is the class of a run that ended in err: cut short by a signal or
// deadline (checked on the context as well, because the error a child process
// returns after its context was cancelled does not wrap the cancellation), an
// environment error, or oxred's own failure.
func errorClass(ctx context.Context, err error) string {
	var ee *envError
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return classCanceled
	case errors.As(err, &ee):
		return classEnvSetup
	}
	return classInternal
}

// reasonMax bounds the recorded message in runes.
const reasonMax = 240

var (
	// userinfo in a URL (a remote with a token) and well-known token shapes.
	reURLUser   = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s@]+@`)
	reTokens    = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|xox[abprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,})`)
	reBearer    = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	reSecretKV  = regexp.MustCompile(`(?i)(["']?[A-Za-z0-9_.-]*(?:token|secret|passw(?:or)?d|passwd|api[_-]?key|apikey|authorization|credential)[A-Za-z0-9_.-]*["']?\s*[=:]\s*)("[^"]*"|'[^']*'|\S+)`)
	reHomePath  = regexp.MustCompile(`(?:/Users|/home)/[^/\s:"'()\[\]]+`)
	reTmpPath   = regexp.MustCompile(`(?:/private)?/var/folders/[^/\s]+/[^/\s]+/T/`)
	reSpaceRuns = regexp.MustCompile(`\s+`)
)

// scrubReason makes a message safe to store in the history and to print on a
// terminal: secrets redacted, home directories and the checkout path
// shortened, control characters and line breaks gone, cut to reasonMax runes.
// The redaction runs before the cut, so a cut cannot leave half a secret.
func scrubReason(s, repoPath string) string {
	s = strings.ToValidUTF8(s, "?")
	s = reURLUser.ReplaceAllString(s, "${1}<redacted>@")
	s = reTokens.ReplaceAllString(s, "<redacted>")
	s = reBearer.ReplaceAllString(s, "$1 <redacted>")
	s = reSecretKV.ReplaceAllString(s, "${1}<redacted>")
	if repoPath != "" && repoPath != "/" {
		s = strings.ReplaceAll(s, strings.TrimRight(repoPath, "/"), ".")
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		s = strings.ReplaceAll(s, strings.TrimRight(home, "/"), "~")
	}
	s = reHomePath.ReplaceAllString(s, "~")
	s = reTmpPath.ReplaceAllString(s, "$TMP/")
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(reSpaceRuns.ReplaceAllString(s, " "))
	if utf8.RuneCountInString(s) > reasonMax {
		s = string([]rune(s)[:reasonMax-1]) + "…"
	}
	return s
}

// reasonOf is the class and the stored message of a finished run; both empty
// for a RED run. The message is the run's reason (an ERROR's error), with the
// first failing test's own words added for the verdicts whose run-level text
// is generic.
func reasonOf(rep *report) (class, msg string) {
	if rep.Verdict == "RED" || rep.Verdict == "" {
		return "", ""
	}
	class = rep.ReasonClass
	if class == "" {
		class = verdictClass(rep.Verdict)
	}
	msg = rep.Reason
	if rep.Error != "" {
		msg = rep.Error
	}
	if rep.Verdict == "HEAD_FAILS" {
		for _, t := range rep.Tests {
			if t.Verdict != vHeadFails && t.Verdict != vFlaky {
				continue
			}
			detail := t.Reason
			for _, h := range t.Head {
				if h.O == oError && h.Msg != "" {
					detail = firstLine(h.Msg)
					break
				}
			}
			msg = strings.TrimSpace(msg + ": " + t.ID + ": " + detail)
			break
		}
	}
	return class, scrubReason(msg, rep.Repo)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
