// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// Compare requirements by module path, independent of grouping, comments and
// order. A newly required module has no old version to test against.
func (r *runner) changedRequirements(ctx context.Context) []string {
	var modules []string
	for _, c := range r.changes {
		if c.Status != 'M' || filepath.Base(c.Path) != "go.mod" || inTestDir(c.Path) {
			continue
		}
		read := func(ref, side string) *modfile.File {
			src, ok := r.rc.bl.get(ctx, ref, c.Path)
			reason := "cannot read "
			if ok {
				if f, err := modfile.ParseLax(c.Path, src, nil); err == nil {
					return f
				}
				reason = "cannot parse "
			}
			r.rep.Tried = append(r.rep.Tried, tried{Variant: "dependency_revert", Files: []string{c.Path}, Result: "skipped: " + reason + side + " " + c.Path})
			return nil
		}
		before, after := read(r.rc.mb, "base"), read(r.rc.head, "head")
		if before == nil || after == nil {
			continue
		}
		old := make(map[string]string)
		for _, req := range before.Require {
			old[req.Mod.Path] = req.Mod.Version
		}
		for _, req := range after.Require {
			if version, ok := old[req.Mod.Path]; ok && version != req.Mod.Version {
				modules = append(modules, req.Mod.Path)
			}
		}
	}
	slices.Sort(modules)
	return slices.Compact(modules)
}

// The file revert keeps head dependencies so new imports resolve. Only a
// confirmed failure on the older graph can supersede its NOT_RED decision.
func (r *runner) dependencyRevert(ctx context.Context, t *tree, targets []*target) error {
	var candidates []*target
	var reasons []string
	for _, tg := range targets {
		tr := tg.tr
		if tg.ad.name() == "go" && (tr.Kind == "changed" || tr.Kind == "helper-changed") &&
			tr.Verdict == vNotRed && tr.Variant == "file_revert" {
			candidates = append(candidates, tg)
			reasons = append(reasons, tr.Reason)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	modules := r.changedRequirements(ctx)
	if len(modules) == 0 {
		return nil
	}
	v := r.fileRevert(ctx)
	v.name = "dependency_revert"
	for _, c := range r.changes {
		switch filepath.Base(c.Path) {
		case "go.mod", "go.sum", "go.work.sum":
			if inTestDir(c.Path) {
				continue
			}
			src, ok := r.rc.bl.get(ctx, r.rc.mb, c.Path)
			if !ok {
				src = nil
			}
			v.files[c.Path] = src
			v.applied = append(v.applied, c.Path)
		}
	}
	if _, err := r.step(ctx, t, v, candidates); err != nil {
		return err
	}
	for i, tg := range candidates {
		if tg.tr.Verdict == vRed {
			tg.tr.Variant = v.name + " " + strings.Join(modules, ", ")
		} else {
			tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = vNotRed, "file_revert", reasons[i]
		}
	}
	return nil
}
