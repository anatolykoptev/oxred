// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// testCoverageEnv set to "1" asks for the changed lines each Go test executes
// on its own (tests[].executed, coverage.per_test).
const testCoverageEnv = "OXRED_TEST_COVERAGE"

// Bounds of that pass: the first perTestCoverMax tests in key order, and the
// wall time after which its running command is ended and no other starts.
const (
	perTestCoverMax    = 8
	perTestCoverBudget = 45 * time.Second
)

// coverPerTest runs the tests of keys one at a time with coverage on and
// returns, per measured test, the changed lines it executed: hits of its own
// profile that agg, the combined run, confirms and that a run of the same
// package without any test (init, TestMain) does not have. A measured test
// that executed none has a non-nil empty entry. A test has no entry when it is
// past a bound, did not report a pass of its own, or left no usable profile.
//
// restore runs after every command. Its error, a test that wrote into the
// clone, ends the pass and is returned like that of any other run.
func (goAdapter) coverPerTest(ctx context.Context, rc *runCtx, keys []string, prod map[string][]int, agg map[string]map[int]bool, restore func(context.Context) error) (out map[string][]uncoveredFile, cmds []string, err error) {
	out = map[string][]uncoveredFile{}
	// coverage passes the aggregate run's sorted, unique keys.
	keys = keys[:min(len(keys), perTestCoverMax)]
	wanted := map[string][]string{} // unit -> names
	var units []string
	for _, k := range keys {
		u, n := splitKey(k)
		if wanted[u] == nil {
			units = append(units, u)
		}
		wanted[u] = append(wanted[u], n)
	}
	plan, reason := newGoCoverPlan(rc, units, prod)
	if reason != "" {
		return out, nil, nil
	}
	previous := rc.passDeadline
	rc.passDeadline = time.Now().Add(perTestCoverBudget)
	if !previous.IsZero() && previous.Before(rc.passDeadline) {
		rc.passDeadline = previous
	}
	defer func() { rc.passDeadline = previous }()

	// A command is not started when the slowest one so far would not fit:
	// ending a test halfway can leave its files in the clone.
	var slowest time.Duration
	// measure runs the test name of unit u, or no test when name is empty.
	measure := func(root, u, name, overlay string) (lines map[string]map[int]bool, ok bool, err error) {
		if ctx.Err() != nil || time.Until(rc.passDeadline) <= slowest {
			return nil, false, ctx.Err()
		}
		// a fresh directory, so no earlier test can have placed the profile
		dir, err := os.MkdirTemp(rc.iso.tmp, "oxredtestcover")
		if err != nil {
			return nil, false, nil
		}
		defer os.RemoveAll(dir)
		prof := filepath.Join(dir, "cover.out")
		start := time.Now()
		pr, cmd, runErr := plan.run(ctx, rc, root, []string{u}, "^"+regexp.QuoteMeta(name)+"$", prof, overlay, "-json")
		slowest = max(slowest, time.Since(start))
		cmds = append(cmds, cmd)
		if err := restore(ctx); err != nil {
			return nil, false, err
		}
		if runErr != nil || pr.Exit != 0 || pr.Signaled || pr.TimedOut {
			return nil, false, nil
		}
		ip := importPath(root, plan.modPath[root], filepath.Join(rc.wt, u))
		if !isolatedGoResult(pr, ip, u, name, rc.iso.run) {
			return nil, false, nil
		}
		lines, readErr := plan.read(ctx, rc, prof, name == "")
		return lines, readErr == nil && len(lines) > 0, nil
	}
	pkg := func(root, u string) error {
		dir, overlay, _ := goChildCoverOverlay(ctx, rc, []string{u}, wanted)
		if dir != "" {
			defer os.RemoveAll(dir)
		}
		noTest, ok, err := measure(root, u, "", overlay)
		if err != nil || !ok {
			return err
		}
		for _, n := range wanted[u] {
			lines, ok, err := measure(root, u, n, overlay)
			if err != nil {
				return err
			}
			if ok {
				out[key(u, n)] = executedLines(lines, noTest, agg)
			}
		}
		return nil
	}
	for _, root := range plan.roots {
		if len(plan.pkgs[root]) == 0 {
			continue // no changed production package in this module
		}
		for _, u := range plan.units[root] {
			if err := pkg(root, u); err != nil {
				return out, cmds, err
			}
		}
	}
	return out, cmds, nil
}

// TestMain can override -run. Verify the selection, including the no-test
// control, from the top-level events before assigning any lines.
func isolatedGoResult(pr procResult, ip, unit, name, runDir string) bool {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	parseGoEvents(pr, map[string]string{ip: unit}, &res, runDir)
	if len(res.UnitErr) != 0 {
		return false
	}
	if name == "" {
		return len(res.Tests) == 0
	}
	return len(res.Tests) == 1 && res.Tests[key(unit, name)].O == oPass
}

// executedLines are the lines hit in lines and agg but not in noTest, files
// and lines ascending. Never nil.
func executedLines(lines, noTest, agg map[string]map[int]bool) []uncoveredFile {
	hits := map[string][]int{}
	for f, ls := range lines {
		for l, hit := range ls {
			if baseline, measured := noTest[f][l]; measured && !baseline && hit && agg[f][l] {
				hits[f] = append(hits[f], l)
			}
		}
	}
	out := []uncoveredFile{}
	for _, f := range sortedFiles(hits) {
		sort.Ints(hits[f])
		out = append(out, uncoveredFile{File: f, Lines: hits[f]})
	}
	return out
}
