// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Mutation: drop the rc.repo root from python()'s venv search and this fails
// by assertion.
func TestPythonInterpreterOrder(t *testing.T) {
	// venv makes <dir>/.venv/bin/python an executable stub and returns it.
	venv := func(dir string) string {
		bin := filepath.Join(dir, ".venv", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(bin, "python")
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	repo, wt := t.TempDir(), t.TempDir()
	rc := &runCtx{repo: repo, wt: wt, opt: &options{}}
	if got := rc.python(); got != "python3" {
		t.Errorf("no venv anywhere: %s, want python3", got)
	}
	repoPy := venv(repo)
	if got := rc.python(); got != repoPy {
		t.Errorf("only the repo has a venv: %s, want %s", got, repoPy)
	}
	wtPy := venv(wt)
	if got := rc.python(); got != wtPy {
		t.Errorf("both have a venv: %s, want the clone's %s", got, wtPy)
	}
	rc.opt.python = "/opt/elsewhere/python"
	if got := rc.python(); got != "/opt/elsewhere/python" {
		t.Errorf("--python: %s, want the option to win", got)
	}
}
