// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Progress is diagnostic, not evidence for a verdict. The parent alone owns
// the descriptor, opened before the lock and before the unique run directory
// exists. Never pass the descriptor, path, or encoder to the runner.
type progressSink struct {
	mu     sync.Mutex // Guards only the bounded, in-memory queue; never held across I/O.
	q      chan progressEvent
	done   chan struct{}
	start  time.Time
	count  int
	closed bool
}

const maxProgressEvents = 2048
const maxProgressBytes = 256 * 1024

type progressEvent struct {
	Seq     int    `json:"seq"`
	Elapsed int64  `json:"elapsed_ms"`
	Stage   string `json:"stage"`
	Variant string `json:"variant,omitempty"`
	Unit    string `json:"unit"`
	Edge    string `json:"edge"`
	Exit    *int   `json:"exit,omitempty"`
}

type progressKey struct{}
type progressScope struct {
	p       *progressSink
	stage   string
	variant string
}

func scopeOf(ctx context.Context) progressScope {
	s, _ := ctx.Value(progressKey{}).(progressScope)
	return s
}

// Only fixed stage and variant labels may enter the stream. Variant names
// used in the full report sometimes contain test names and source paths.
func stageClass(s reasonText) string {
	switch s {
	case stageResolve, stageDiff, stagePolicy, stageHoldout, stageClone, stageLink, stageSetup, stageIdentify, stageExecute, stageCoverage, stageMutants:
		return string(s)
	default:
		return "other"
	}
}

func variantClass(name string) string {
	switch n := strings.TrimSuffix(name, "#confirm"); n {
	case "head", "base", "file_revert", "fine_revert", "dependency_revert":
		return n
	default:
		if strings.HasPrefix(n, "mutant ") {
			return "mutant"
		}
		if strings.HasPrefix(n, "line_mutant") {
			return "line_mutant"
		}
		return "other"
	}
}

// There cannot be more than maxProgressEvents sends in the sink's lifetime,
// so a channel of that capacity can accept every event even if the worker
// stalls on its very first write. No process timer or host lock waits for it.
func (s progressScope) emit(unit, edge string, code *int) {
	p := s.p
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.count >= maxProgressEvents {
		return
	}
	p.count++
	ev := progressEvent{p.count, time.Since(p.start).Milliseconds(), s.stage, s.variant, unit, edge, nil}
	if code != nil {
		n := *code
		ev.Exit = &n
	}
	if p.count == maxProgressEvents {
		ev.limit()
	}
	p.q <- ev
}

func (e *progressEvent) limit() {
	e.Stage, e.Variant, e.Unit, e.Edge, e.Exit = "limit", "", "stream", "end", nil
}

func startProgress(w io.WriteCloser) *progressSink {
	p := &progressSink{q: make(chan progressEvent, maxProgressEvents), done: make(chan struct{}), start: time.Now()}
	go func() {
		defer close(p.done)
		defer w.Close()
		size := 0
		for ev := range p.q {
			b, err := json.Marshal(ev)
			if err != nil {
				return
			}
			if size+len(b)+1 > maxProgressBytes-128 {
				ev.limit()
				b, _ = json.Marshal(ev)
			}
			b = append(b, '\n')
			n, err := w.Write(b)
			if err != nil || n != len(b) {
				return
			}
			size += n
			if ev.Stage == "limit" {
				return
			}
		}
	}()
	return p
}

const progressDrain = 100 * time.Millisecond

// The optional stream may be lost if a local filesystem stops responding.
// Do not wait forever, and do not close a descriptor under an outstanding
// write. Its worker owns Close and an exiting CLI releases it at process exit.
func (p *progressSink) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.q)
	}
	p.mu.Unlock()
	timer := time.NewTimer(progressDrain)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
	}
}

func progressCollides(path string, targets []string) bool {
	for _, t := range targets {
		if t != "" && (samePath(path, t) || strings.EqualFold(resolveLinks(path), resolveLinks(t))) {
			return true
		}
	}
	return false
}

// Require a new leaf in an existing canonical, owner-private directory.
// Refuse aliases even when both reserved output names don't exist yet.
// A same-user unsandboxed process can still alter the path independently.
func openProgress(path, jsonOut, history string, publish []string) (*progressSink, error) {
	if path == "" {
		return nil, nil
	}
	bad := errors.New("progress requires a new regular file in an existing, canonical owner-private directory, separate from run outputs and locks")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, bad
	}
	dir := filepath.Dir(path)
	actual, err := filepath.EvalSymlinks(dir)
	if err != nil || actual != dir {
		return nil, bad
	}
	pi, err := os.Lstat(dir)
	if err != nil || !pi.IsDir() || pi.Mode().Perm()&077 != 0 {
		return nil, bad
	}
	st, ok := pi.Sys().(*syscall.Stat_t)
	if !ok || uint32(os.Geteuid()) != st.Uid {
		return nil, bad
	}
	lp, err := lockPath()
	if err != nil {
		return nil, bad
	}
	hp, err := historyPath(history)
	if err != nil {
		return nil, bad
	}
	targets := append([]string{jsonOut, hp, lp}, publish...)
	for i := 0; i < lockSlots(); i++ {
		targets = append(targets, fmt.Sprintf("%s.%d", lp, i))
	}
	qd := strings.ToLower(resolveLinks(queueDir(lp)))
	// The queue owns this whole subtree, including future ticket names.
	low := strings.ToLower(path)
	if low == qd || strings.HasPrefix(low, qd+string(filepath.Separator)) || progressCollides(path, targets) {
		return nil, bad
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, bad
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(pi, opened) {
		return nil, bad
	}
	leaf := filepath.Base(path)
	f, err := root.OpenFile(leaf, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, bad
	}
	// Recheck by inode on this filesystem after atomic exclusive creation.
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || progressCollides(path, targets) {
		f.Close()
		if now, e := root.Lstat(leaf); e == nil && fi != nil && os.SameFile(now, fi) {
			_ = root.Remove(leaf)
		}
		return nil, bad
	}
	return startProgress(f), nil
}
