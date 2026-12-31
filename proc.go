// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// killGrace is the `timeout -k` equivalent: after SIGTERM to the process
// group, wait this long before SIGKILL.
var killGrace = 30 * time.Second

type procResult struct {
	Stdout, Stderr []byte
	Exit           int
	Signaled       bool // ended by a signal, not an exit
	TimedOut       bool
	Report         []byte // what the process wrote to fd 3 (runProcReport)
}

// reportFD is the descriptor a runner writes its machine report to: a pipe
// oxred reads, so no report file sits where test code can rewrite it.
const (
	reportFD   = 3
	reportPath = "/dev/fd/3"
)

// reportDrain bounds the wait for the report pipe to close once the process
// group is gone (a process that left the group could hold it open).
var reportDrain = 5 * time.Second

// cleanEnv drops git variables a hook may have exported (a test run in a
// scratch repo must never write into the caller's repo) and applies extra.
func cleanEnv(extra ...string) []string {
	drop := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_OBJECT_DIRECTORY": true, "GIT_COMMON_DIR": true, "GIT_PREFIX": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	}
	set := map[string]bool{}
	for _, e := range extra {
		set[strings.SplitN(e, "=", 2)[0]] = true
	}
	var out []string
	for _, e := range os.Environ() {
		k := strings.SplitN(e, "=", 2)[0]
		if drop[k] || set[k] {
			continue
		}
		out = append(out, e)
	}
	return append(out, extra...)
}

// runProc runs name+args niced, in its own process group, killed as a group
// (TERM, then KILL after killGrace) on timeout or cancel. Stray children
// (vitest workers, test binaries) are killed after a normal exit too.
func runProc(ctx context.Context, dir string, env []string, timeout time.Duration, name string, args ...string) (procResult, error) {
	return runProcReport(ctx, dir, env, timeout, false, name, args...)
}

// runProcReport is runProc with, when report is set, a pipe on fd 3 whose
// content lands in procResult.Report.
func runProcReport(ctx context.Context, dir string, env []string, timeout time.Duration, report bool, name string, args ...string) (procResult, error) {
	scope := scopeOf(ctx)
	scope.emit("command", "begin", nil)
	res, err := runSupervised(ctx, dir, env, timeout, report, name, args...)
	if err != nil {
		scope.emit("command", "end", nil)
	} else {
		scope.emit("command", "end", &res.Exit)
	}
	return res, err
}

func runSupervised(ctx context.Context, dir string, env []string, timeout time.Duration, report bool, name string, args ...string) (procResult, error) {
	full := append([]string{"-n", "10", name}, args...)
	cmd := exec.Command("nice", full...)
	cmd.Dir = dir
	cmd.Env = env
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var rp *os.File
	var rbuf bytes.Buffer
	rdone := make(chan error, 1)
	if report {
		r, w, err := os.Pipe()
		if err != nil {
			return procResult{}, err
		}
		rp = r
		cmd.ExtraFiles = []*os.File{w} // fd 3
		defer r.Close()
		if err := cmd.Start(); err != nil {
			w.Close()
			return procResult{}, err
		}
		w.Close()
		go func() { _, err := io.Copy(&rbuf, r); rdone <- err }()
	} else if err := cmd.Start(); err != nil {
		return procResult{}, err
	}
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var timer <-chan time.Time
	if timeout > 0 {
		timer = time.After(timeout)
	}
	var werr error
	timedOut := false
	select {
	case werr = <-done:
	case <-timer:
		timedOut = true
	case <-ctx.Done():
		timedOut = true
	}
	if timedOut {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case werr = <-done:
		case <-time.After(killGrace):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			werr = <-done
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL) // leftovers in the group
	res := procResult{Stdout: so.Bytes(), Stderr: se.Bytes(), TimedOut: timedOut}
	if rp != nil {
		select {
		case <-rdone:
			res.Report = rbuf.Bytes()
		case <-time.After(reportDrain):
			_ = rp.Close()
			<-rdone
			return res, errors.New("the report pipe stayed open after the runner exited: a process outside its group holds it")
		}
	}
	var ee *exec.ExitError
	switch {
	case werr == nil:
	case errors.As(werr, &ee):
		res.Exit = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			res.Signaled = true
		}
	default:
		return res, werr
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}

// tail returns the last n lines of s.
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// testEnv is cleanEnv minus credentials, for the code under check.
func testEnv(extra ...string) []string {
	var out []string
	for _, e := range cleanEnv(extra...) {
		if !secretName(strings.SplitN(e, "=", 2)[0]) {
			out = append(out, e)
		}
	}
	return out
}

// secretName: test code under check is untrusted; it gets no credentials.
func secretName(k string) bool {
	u := strings.ToUpper(k)
	for _, w := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "API_KEY", "PRIVATE_KEY", "ACCESS_KEY"} {
		if strings.Contains(u, w) {
			return true
		}
	}
	return strings.HasPrefix(u, "AWS_") || strings.HasPrefix(u, "GH_") || u == "SSH_AUTH_SOCK" || strings.HasPrefix(u, "GIT_CONFIG")
}
