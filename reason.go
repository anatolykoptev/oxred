// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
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

// reasonText is the type of everything the history stores as a run's reason.
// It is a closed type: its values come from the constants in this package,
// from reasonf (a constant format with counts and repository identifiers as
// arguments: test IDs, policy rule ids, argv names) and from nothing else. The
// free text of a report (rep.Reason, rep.Error, a test's runner output) is a
// plain string, so assigning it to a history field is a compile error; a
// conversion has to be written out here, where a reviewer looks for it.
type reasonText string

// reasonf formats a reason text. The format is a constant of this package;
// every argument is a number or a repository identifier, never output of a
// runner, a remote or an error.
func reasonf(format string, args ...any) reasonText {
	return reasonText(fmt.Sprintf(format, args...))
}

// The phases of run(), recorded on the report as it advances so a failed run
// can say where it ended without quoting the error. Fixed words.
const (
	stageResolve  reasonText = "resolve"
	stageDiff     reasonText = "diff"
	stagePolicy   reasonText = "policy"
	stageHoldout  reasonText = "holdout"
	stageClone    reasonText = "clone"
	stageLink     reasonText = "link"
	stageSetup    reasonText = "setup"
	stageIdentify reasonText = "identify"
	stageExecute  reasonText = "execute"
	stageCoverage reasonText = "coverage"
	stageMutants  reasonText = "mutants"
)

// The stored text of the environment gaps that end a run INCONCLUSIVE. The
// report keeps the detailed reason (the package, the --link to pass).
const (
	briefTypescript   reasonText = "typescript is not resolvable in the clone: pass --link node_modules"
	briefVitest       reasonText = "vitest is not installed in the clone: pass --link node_modules"
	briefVitestImport reasonText = "vitest cannot resolve a dependency the caller's checkout has: pass --link node_modules"
	briefPytestImport reasonText = "pytest cannot import a module that is not in the head tree: install it in the interpreter"
	briefUnspecified  reasonText = "environment gap"
)

// briefLock is the stored text of a run that could not take the host lock.
// The wait and the lock file are named; the lock path and the run holding a slot are not.
const briefLock reasonText = "host lock unavailable: no oxred run slot was taken (OXRED_LOCK_WAIT elapsed or the lock file failed)"

// envError marks an error that comes from the caller's environment (an
// unreachable PR or commit, a --link source that is not there): the run ends
// ERROR with class env_setup, not internal. msg is the full error for the
// report; brief is the fixed line the history stores in its place.
type envError struct {
	msg   string
	brief reasonText
}

func (e *envError) Error() string { return e.msg }

// classifyError is the class of a run that ended in err, and the fixed brief
// of an environment error: cut short by a signal or deadline (checked on the
// context as well, because the error a child process returns after its
// context was cancelled does not wrap the cancellation), an environment
// error, or oxred's own failure.
func classifyError(ctx context.Context, err error) (class string, brief reasonText) {
	var ee *envError
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return classCanceled, ""
	case errors.As(err, &ee):
		return classEnvSetup, ee.brief
	}
	return classInternal, ""
}

// reasonMax bounds the recorded message in runes.
const reasonMax = 240

var (
	reHomePath  = regexp.MustCompile(`(?:/Users|/home)/[^/\s:"'()\[\]]+`)
	reTmpPath   = regexp.MustCompile(`(?:/private)?/var/folders/[^/\s]+/[^/\s]+/T/`)
	reSpaceRuns = regexp.MustCompile(`\s+`)
)

// scrubReason makes oxred's own reason text safe for the history and a
// terminal: home directories and the checkout path shortened, control
// characters and line breaks gone, cut to reasonMax runes. It is not a secret
// filter: a reasonText holds fixed text, counts and repository identifiers
// (test IDs, policy rule ids, argv names), and no runner or error output.
func scrubReason(in reasonText, repoPath string) reasonText {
	s := strings.ToValidUTF8(string(in), "?")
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
	return reasonText(s)
}

// reasonOf is the class and the stored message of a finished run; both empty
// for a RED run. The message is a reasonText built from oxred's own text: the
// run's note (fixed text and counts, set where the verdict is decided), the
// phase an ERROR ended in, an environment error's fixed brief, and for
// HEAD_FAILS the first failing test's ID and how it failed. The report's free
// text (rep.Reason, rep.Error, a test's output) cannot be assigned to the
// result: they are strings, and stay in the report only.
func reasonOf(rep *report) (class string, msg reasonText) {
	if rep.Verdict == "RED" || rep.Verdict == "" {
		return "", ""
	}
	class = rep.ReasonClass
	if class == "" {
		class = verdictClass(rep.Verdict)
	}
	switch rep.Verdict {
	case "ERROR":
		msg = errorBrief(rep, class)
	case "HEAD_FAILS":
		msg = rep.note
		for _, t := range rep.Tests {
			if t.Verdict != vHeadFails && t.Verdict != vFlaky {
				continue
			}
			msg += reasonf("; first: %s %s", t.ID, headOutcomeWord(t))
			break
		}
	default:
		msg = rep.note
	}
	return class, scrubReason(msg, rep.Repo)
}

// errorBrief is the stored text of an ERROR run: fixed words and the phase.
// A summary imported from a file carries neither, and gets the class alone.
func errorBrief(rep *report, class string) reasonText {
	at := reasonText("")
	if rep.stage != "" {
		at = " during " + rep.stage
	}
	switch class {
	case classCanceled:
		return "canceled" + at
	case classEnvSetup:
		if rep.brief != "" {
			return rep.brief
		}
		return "environment error" + at
	}
	return "internal error" + at
}

// headOutcomeWord says how a test failed at head, in oxred's words: flaky
// (the head runs disagree), fails (an assertion or test failure) or errors
// (it did not build, collect or start).
func headOutcomeWord(t *testReport) string {
	if t.Verdict == vFlaky {
		return "flaky"
	}
	for _, h := range t.Head {
		if h.O == oFail {
			return "fails"
		}
	}
	return "errors"
}
