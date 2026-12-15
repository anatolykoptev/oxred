// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Per-test verdicts.
const (
	vRed       = "RED"
	vNotRed    = "NOT_RED"
	vBuildOnly = "BUILD_ONLY"
	vHeadFails = "HEAD_FAILS"
	vFlaky     = "FLAKY"
	vSkipped   = "SKIPPED"
	vAbsent    = "ABSENT"
	vUnstable  = "UNSTABLE_ON_BASE"
	// vNoProd: the change touches no production file (test-only, lint-only).
	vNoProd = "NO_PROD_CHANGE"
	// noProdReason is the one reason text of a NO_PROD_CHANGE verdict.
	noProdReason = "the change touches no production file: a test-only or config-only change has nothing to guard"
	// vInconclusive: neither the file nor the fine revert builds, and the
	// single-unit reverts that do build leave the test passing: they may not
	// reach the code the test guards.
	vInconclusive = "INCONCLUSIVE"
)

// variant is a set of file contents applied over head (nil = delete).
type variant struct {
	name    string
	files   map[string][]byte
	applied []string
	// incomplete: some production file could not be reverted and stays at
	// head, so a pass on this variant does not show the test misses the change.
	incomplete bool
	// keepsNew: the fine revert keeps declarations or modules the change
	// added (TS/Python), so a file-level RED there may only be a missing
	// symbol and must hold on this variant too.
	keepsNew bool
	// revert: a revert variant; it runs with the base version of runner
	// config (see runnerCfgs), so a change cannot steer its own gate.
	revert bool
}

// runVariant applies v, runs (only == nil: whole units), restores the tree.
// Tests that vanish mid-run (a Go panic kills the binary) are rerun one by one.
func (r *runner) runVariant(ctx context.Context, t *tree, v variant, units map[adapter][]string, only map[adapter][]string) (runResult, error) {
	res := runResult{Tests: map[string]tres{}, UnitErr: map[string]string{}}
	files := v.files
	if v.revert && len(r.baseCfg) > 0 {
		files = map[string][]byte{}
		for p, c := range r.baseCfg {
			files[p] = c
		}
		for p, c := range v.files {
			files[p] = c
		}
	}
	if err := t.apply(files); err != nil {
		return res, err
	}
	defer func() { _ = t.restore(ctx) }()
	for _, a := range r.ads {
		us := uniq(units[a])
		var on []string
		if only != nil {
			on = uniq(only[a])
			if len(on) == 0 {
				continue
			}
		}
		if len(us) == 0 {
			continue
		}
		rr, err := a.run(ctx, r.rc, us, on)
		r.cmd(fmt.Sprintf("[%s] %s", v.name, rr.Cmd))
		if err != nil {
			return res, err
		}
		merge(&res, rr)
		if on == nil {
			continue
		}
		var missing []string
		for _, k := range on {
			u, _ := splitKey(k)
			if res.get(k, u).O == oAbsent && res.UnitErr[u] == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 && len(missing) < len(on) && len(missing) <= 10 {
			for _, k := range missing {
				u, _ := splitKey(k)
				one, err := a.run(ctx, r.rc, []string{u}, []string{k})
				if err != nil {
					return res, err
				}
				adoptRetry(&res, k, one)
			}
		}
	}
	if err := t.restore(ctx); err != nil {
		return res, err
	}
	sum := runSummary{Variant: v.name, Counts: map[outcome]int{}}
	for _, tr := range res.Tests {
		sum.Counts[tr.O]++
	}
	if len(res.UnitErr) > 0 {
		sum.UnitErrs = map[string]string{}
		for u, e := range res.UnitErr {
			sum.UnitErrs[u] = tail(e, 4)
		}
	}
	r.rep.Runs = append(r.rep.Runs, sum)
	return res, nil
}

func merge(dst *runResult, src runResult) {
	for k, v := range src.Tests {
		dst.Tests[k] = v
	}
	for k, v := range src.UnitErr {
		dst.UnitErr[k] = v
	}
	dst.mergeEvidence(src)
}

// adoptRetry takes the isolated retry of the missing target k into res: its
// verdict, and its typed evidence (a retry that hit oxred's deadline keeps the
// whole run's Deadline).
func adoptRetry(res *runResult, k string, one runResult) {
	if tr, ok := one.Tests[k]; ok {
		res.Tests[k] = tr
	}
	res.mergeEvidence(one)
}

func uniq(s []string) []string {
	m := map[string]bool{}
	var out []string
	for _, x := range s {
		if !m[x] {
			m[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

func (r *runner) baseVariant(ctx context.Context) variant {
	v := variant{name: "base", files: map[string][]byte{}}
	for _, c := range r.changes {
		src, ok := r.rc.bl.get(ctx, r.rc.mb, c.Path)
		if ok {
			v.files[c.Path] = src
		} else {
			v.files[c.Path] = nil
		}
	}
	return v
}

func (r *runner) fileRevert(ctx context.Context) variant {
	v := variant{name: "file_revert", files: map[string][]byte{}, revert: true}
	for _, p := range r.prod {
		src, ok := r.rc.bl.get(ctx, r.rc.mb, p)
		if ok {
			v.files[p] = src
			if codeLang(p) == "rust" && r.status[p] == 'M' {
				if headSrc, headOK := r.rc.bl.get(ctx, r.rc.head, p); headOK {
					v.files[p] = rustRevertKeepingTests(ctx, r.rc, p, src, headSrc)
				}
			}
		} else {
			v.files[p] = nil
		}
		v.applied = append(v.applied, p)
	}
	return v
}

// goPkgNames lists top-level names in the package's other non-test files at head.
func (r *runner) goPkgNames(ctx context.Context, file string) map[string]bool {
	names := map[string]bool{}
	dir := filepath.Dir(file)
	for _, f := range r.rc.bl.list(ctx, r.rc.head, dir) {
		if f == file || !strings.HasSuffix(f, ".go") || strings.HasSuffix(f, "_test.go") || filepath.Dir(f) != dir {
			continue
		}
		src, _ := r.rc.bl.get(ctx, r.rc.head, f)
		if _, _, ds, err := goDecls(src); err == nil {
			for _, d := range ds {
				for _, n := range d.names {
					names[n] = true
				}
			}
		}
	}
	return names
}

// key is the identity of a mutant: its file and id. An id alone is the
// declaration name, which two new files can share.
func (m mutant) key() string { return m.file + "\x00" + m.id }

type mutant struct {
	id, file string
	content  []byte
	// newFile: a stub of a function in a file the change adds (not of a new
	// function inside a changed file).
	newFile bool
}

// fineRevert: Go files get a declaration-level revert (changed function bodies
// and values back to base, new declarations and types kept, imports fixed);
// other code files a hunk-level revert that keeps import-only hunks and
// hunks adding new top-level declarations; non-code files go back to base.
// Also returns the single-unit mutants for the last fallback.
func (r *runner) fineRevert(ctx context.Context) (variant, []mutant, []mutant) {
	v := variant{name: "fine_revert", files: map[string][]byte{}, revert: true}
	var units, stubs []mutant
	rustIndex := map[string]rustFunctionIndex{}
	for _, p := range r.prod {
		if codeLang(p) == "rust" {
			rustIndex = r.rustBaseFunctionIndex(ctx)
			break
		}
	}
	for _, p := range r.prod {
		st := r.status[p]
		baseSrc, _ := r.rc.bl.get(ctx, r.rc.mb, p)
		headSrc, _ := r.rc.bl.get(ctx, r.rc.head, p)
		switch {
		case st == 'D':
			v.files[p] = baseSrc
			v.applied = append(v.applied, "restore deleted "+p)
			continue
		case st == 'A' && codeLang(p) == "go":
			_, _, ds, err := goDecls(headSrc)
			if err != nil {
				continue
			}
			for _, d := range ds {
				if d.kind == "func" {
					if out, ap, err := goRevert(filepath.Join(r.rc.wt, p), nil, headSrc, goRevertSpec{stub: map[string]bool{d.key: true}}); err == nil && len(ap) > 0 {
						stubs = append(stubs, mutant{id: "stub " + d.key, file: p, content: out, newFile: true})
					}
				}
			}
			continue
		case st == 'A' && codeLang(p) == "rust":
			// A function of a file the change adds gets the named stub it would
			// get in a changed file, unless the merge base has the same function
			// under the same name and tokens: a move into a new module is not a
			// new function and must not be stubbed. The new-file stubs share the
			// Go both-trees gate below.
			index := rustIndex[(rustAdapter{}).unitAt(ctx, r.rc, p)]
			for _, fn := range rustMutatedFns(nil, headSrc, index) {
				if content := rustStubFunction(headSrc, fn); len(content) > 0 {
					stubs = append(stubs, mutant{id: "stub " + fn.name, file: p, content: content, newFile: true})
				}
			}
			continue
		case st == 'A':
			if l := codeLang(p); l == "ts" || l == "py" {
				v.keepsNew = true
				v.applied = append(v.applied, p+": added module kept")
			}
			continue
		}
		switch codeLang(p) {
		case "go":
			changed, added, _, err := goChangedUnits(baseSrc, headSrc)
			if err != nil {
				v.files[p] = baseSrc
				v.applied = append(v.applied, "file revert (unparsable) "+p)
				continue
			}
			all := map[string]bool{}
			pkg := r.goPkgNames(ctx, p)
			full := filepath.Join(r.rc.wt, p)
			for _, d := range changed {
				if d.kind != "type" {
					all[d.key] = true
				}
				if out, ap, err := goRevert(full, baseSrc, headSrc, goRevertSpec{revert: map[string]bool{d.key: true}, readd: true, pkgNames: pkg}); err == nil && len(ap) > 0 {
					units = append(units, mutant{id: d.key, file: p, content: out})
				}
			}
			for _, d := range added {
				if d.kind == "func" {
					if out, ap, err := goRevert(full, baseSrc, headSrc, goRevertSpec{stub: map[string]bool{d.key: true}, pkgNames: pkg}); err == nil && len(ap) > 0 {
						stubs = append(stubs, mutant{id: "stub " + d.key, file: p, content: out})
					}
				}
			}
			if len(all) == 0 {
				continue
			}
			out, ap, err := goRevert(full, baseSrc, headSrc, goRevertSpec{revert: all, readd: true, pkgNames: pkg})
			if err != nil {
				v.applied = append(v.applied, fmt.Sprintf("%s: decl revert failed: %v", p, err))
				v.incomplete = true
				continue
			}
			v.files[p] = out
			for _, a := range ap {
				v.applied = append(v.applied, p+": "+a)
			}
		case "ts", "py":
			hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, p)
			if err != nil {
				continue
			}
			pat := patterns[codeLang(p)]
			pick := func(i int) bool { return !keepInFine(hs[i], pat) }
			n := 0
			for i := range hs {
				if !pick(i) && len(hs[i].Old) == 0 && !allImports(hs[i].New, pat) {
					v.keepsNew = true
				}
				if pick(i) {
					n++
					units = append(units, mutant{id: fmt.Sprintf("hunk %s@%d", p, hs[i].NewStart), file: p,
						content: revertHunks(headSrc, hs, func(j int) bool { return j == i })})
				}
			}
			if n > 0 {
				v.files[p] = revertHunks(headSrc, hs, pick)
				v.applied = append(v.applied, fmt.Sprintf("%s: reverted %d of %d hunks (kept imports and new declarations)", p, n, len(hs)))
			}
		case "rust":
			reverted := rustRevertKeepingTests(ctx, r.rc, p, baseSrc, headSrc)
			v.files[p] = reverted
			v.applied = append(v.applied, "file revert "+p)
			// The named stubs need only the two blobs: a hunk-read failure
			// costs the hunk mutants and marks the variant incomplete, it does
			// not take the stubs with it. The crate's merge-base index keeps a
			// function moved in from another file out of the stubs.
			index := rustIndex[(rustAdapter{}).unitAt(ctx, r.rc, p)]
			for _, fn := range rustMutatedFns(baseSrc, headSrc, index) {
				if content := rustStubFunction(headSrc, fn); len(content) > 0 {
					units = append(units, mutant{id: "stub " + fn.name, file: p, content: content})
				}
			}
			hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, p)
			if err != nil {
				v.applied = append(v.applied, fmt.Sprintf("%s: hunk read failed: %v", p, err))
				v.incomplete = true
				continue
			}
			rows := rustTestRows(headSrc)
			for i := range hs {
				if rustHunkInTests(hs[i], rows) {
					continue
				}
				units = append(units, mutant{id: fmt.Sprintf("hunk %s@%d", p, hs[i].NewStart), file: p,
					content: revertHunks(headSrc, hs, func(j int) bool { return j == i })})
			}
		default:
			v.files[p] = baseSrc
			v.applied = append(v.applied, "file revert "+p)
			units = append(units, mutant{id: "file " + p, file: p, content: baseSrc})
		}
	}
	return v, r.orderRustMutants(units), stubs
}

// orderRustMutants puts the Rust mutants most likely to decide a target
// inside the --max-mutants cap: named stubs whose bare name appears in the
// target body or test name (as a whole identifier or a snake_case component),
// then the other named stubs of files whose inline tests are under check,
// then hunk reverts. Named stubs compile far more often than partial reverts
// of a Rust type refactor, so the hunks are the fallback rather than the
// first spend of the cap. Rust diffs can add dozens of small hunks across a
// workspace; the input order is the file order and would otherwise spend the
// whole cap before reaching the crate under test.
func (r *runner) orderRustMutants(muts []mutant) []mutant {
	return r.orderRustMutantsFor(muts, r.targets)
}

func (r *runner) orderRustMutantsFor(muts []mutant, targets []*target) []mutant {
	type scored struct {
		m          mutant
		group      int
		score, idx int
	}
	targetTokens := make([]map[string]bool, len(targets))
	fileScore := map[string]int{}
	for i, tg := range targets {
		tokens := map[string]bool{}
		for _, tok := range identRe.FindAllString(tg.tr.body+"\n"+tg.name, -1) {
			tokens[tok] = true
			for _, part := range strings.Split(tok, "_") {
				tokens[part] = true
			}
		}
		targetTokens[i] = tokens
		fileScore[tg.tr.file] += 5
	}
	var rs []scored
	var pos []int
	for i, m := range muts {
		if !strings.HasSuffix(m.file, ".rs") {
			continue
		}
		pos = append(pos, i)
		s := scored{m: m, idx: i, score: fileScore[m.file]}
		if strings.HasPrefix(m.id, "stub ") {
			s.group = 1
			name := strings.TrimPrefix(m.id, "stub ")
			direct := false
			for _, tokens := range targetTokens {
				if tokens[name] {
					s.score += 100
					direct = true
				}
			}
			if direct {
				s.group = 0
			}
		} else {
			s.group = 2
		}
		rs = append(rs, s)
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].group != rs[j].group {
			return rs[i].group < rs[j].group
		}
		if rs[i].score != rs[j].score {
			return rs[i].score > rs[j].score
		}
		return rs[i].idx < rs[j].idx
	})
	for i, at := range pos {
		muts[at] = rs[i].m
	}
	return muts
}

// failKind decides whether a failure on a revert is a real behaviour failure,
// or an API-shape failure of a dynamic language (the test calls a symbol,
// keyword or module the revert removed: the runtime twin of a compile error).
// The message table is only a first filter: the structural guard is in
// execute, where a TS/Python file-level RED must also hold on the fine revert
// whenever the change adds declarations or modules.
func (r *runner) failKind(t *target, tr tres) outcome {
	if tr.O != oFail || t.ad.name() == "go" {
		return tr.O
	}
	lang := codeLang(t.tr.file)
	if _, ok := patterns[lang]; !ok {
		return tr.O
	}
	if apiShape(lang, tr.Msg, r.shape) {
		return oError
	}
	return oFail
}

// shapeOracle answers what the change introduced, for apiShape.
type shapeOracle struct {
	added   map[string]bool      // identifiers on added production lines
	sig     map[string]bool      // functions whose signature line the change added or edited
	newMods []string             // added production modules, path without extension
	inBase  func(id string) bool // does id occur anywhere in the merge-base tree
}

// apiShape: msg names a symbol the change introduced (on an added production
// line and nowhere in the merge-base tree), a function whose signature the
// change edited (arity errors), or a module the change added.
func apiShape(lang, msg string, o shapeOracle) bool {
	for _, re := range patterns[lang].apiErr {
		for _, m := range re.FindAllStringSubmatch(msg, -1) {
			for i, name := range re.SubexpNames() {
				v := m[i]
				if v == "" {
					continue
				}
				switch name {
				case "id":
					if o.sig[v] || (o.added[v] && (o.inBase == nil || !o.inBase(v))) {
						return true
					}
				case "sig":
					if o.sig[v] {
						return true
					}
				case "mod":
					if newModule(v, lang, o.newMods) {
						return true
					}
				}
			}
		}
	}
	return false
}

// newModule: does an import spec ("pkg.newmod", "./newmod", "/src/newmod.ts")
// name one of the modules the change added?
func newModule(spec, lang string, mods []string) bool {
	if lang == "py" {
		spec = strings.ReplaceAll(spec, ".", "/")
	} else {
		spec = strings.TrimSuffix(spec, filepath.Ext(spec))
		for strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || strings.HasPrefix(spec, "/") {
			spec = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(spec, "./"), "../"), "/")
		}
	}
	if spec == "" {
		return false
	}
	for _, m := range mods {
		if m == spec || strings.HasSuffix(m, "/"+spec) {
			return true
		}
	}
	return false
}

// sigLineRe matches a line that declares or re-declares a function's
// signature (Python def, JS/TS function, method, or arrow binding).
var sigLineRe = regexp.MustCompile(`\b(?:def|function\*?)\s+([A-Za-z_]\w*)\s*\(|^\s*(?:export\s+)?(?:async\s+)?(?:static\s+)?([A-Za-z_]\w*)\s*\([^)]*\)\s*(?::\s*[\w<>\[\], |]+)?\s*\{\s*$|\b([A-Za-z_]\w*)\s*[=:]\s*(?:async\s*)?(?:\([^)]*\)|\w+)\s*=>`)

func (r *runner) computeShape(ctx context.Context) {
	o := shapeOracle{added: map[string]bool{}, sig: map[string]bool{}}
	for _, p := range r.prod {
		if r.status[p] == 'A' && (codeLang(p) == "ts" || codeLang(p) == "py") {
			m := strings.TrimSuffix(p, filepath.Ext(p))
			o.newMods = append(o.newMods, m, strings.TrimSuffix(m, "/__init__"), strings.TrimSuffix(m, "/index"))
		}
		hs, err := diffHunks(ctx, r.rc.repo, r.rc.mb, r.rc.head, p)
		if err != nil {
			continue
		}
		for _, h := range hs {
			for _, l := range h.New {
				for _, id := range identRe.FindAllString(l, -1) {
					o.added[id] = true
				}
				for _, m := range sigLineRe.FindAllStringSubmatch(l, -1) {
					for _, g := range m[1:] {
						if g != "" {
							o.sig[g] = true
						}
					}
				}
			}
		}
	}
	cache := map[string]bool{}
	repo, mb := r.rc.repo, r.rc.mb
	o.inBase = func(id string) bool {
		if v, ok := cache[id]; ok {
			return v
		}
		_, err := gitCmd(ctx, repo, "grep", "-q", "-w", "-F", "-e", id, mb, "--")
		cache[id] = err == nil
		return cache[id]
	}
	r.shape = o
}

func (r *runner) unitsOf(ts []*target) map[adapter][]string {
	m := map[adapter][]string{}
	for _, t := range ts {
		m[t.ad] = append(m[t.ad], t.unit)
	}
	return m
}

func keysOf(ts []*target) map[adapter][]string {
	m := map[adapter][]string{}
	for _, t := range ts {
		m[t.ad] = append(m[t.ad], t.key)
	}
	return m
}

// execute runs head twice, base once (PASS_TO_PASS baseline), then the revert
// ladder: file revert -> fine revert -> single-unit mutants.
func (r *runner) execute(ctx context.Context, t *tree) error {
	r.computeShape(ctx)
	r.loadBaseCfg(ctx)
	// scope units: target units, holdout units, and (Go) packages of changed prod files
	units := r.unitsOf(r.targets)
	for a, ks := range r.hoKeys {
		for _, k := range ks {
			u, _ := splitKey(k)
			units[a] = append(units[a], u)
		}
	}
	for _, a := range r.ads {
		if a.name() != "go" {
			continue
		}
		for _, p := range r.prod {
			if codeLang(p) == "go" && r.status[p] != 'D' {
				d := filepath.Dir(p)
				if len(a.scope(ctx, r.rc, d)) > 0 {
					units[a] = append(units[a], d)
				}
			}
		}
	}
	// base run: whole scope at merge-base (the PASS_TO_PASS baseline)
	var baseRes runResult
	if !r.rc.opt.noP2P {
		var err error
		if baseRes, err = r.runVariant(ctx, t, r.baseVariant(ctx), units, nil); err != nil {
			return err
		}
	}
	// head run A: whole scope + holdout
	hov := variant{name: "head", files: map[string][]byte{}}
	for p, c := range r.holdout {
		hov.files[p] = c
	}
	hA := time.Now()
	headA, err := r.runVariant(ctx, t, hov, units, nil)
	r.headRun = max(r.headRun, time.Since(hA))
	if err != nil {
		return err
	}
	// regression candidates: passed at base, fail at head, not targets
	isTarget := map[string]bool{}
	for _, tg := range r.targets {
		isTarget[tg.key] = true
	}
	var regress []string
	regAd := map[string]adapter{}
	for k, hres := range headA.Tests {
		if isTarget[k] || hres.O != oFail {
			continue
		}
		if b, ok := baseRes.Tests[k]; ok && b.O == oPass {
			regress = append(regress, k)
		}
	}
	r.findUnidentified(ctx, baseRes, headA)
	// head run B: targets + holdout + regression candidates
	onlyB := keysOf(r.targets)
	for a, ks := range r.hoKeys {
		onlyB[a] = append(onlyB[a], ks...)
	}
	for _, k := range regress {
		u, _ := splitKey(k)
		for _, a := range r.ads {
			for _, uu := range units[a] {
				if uu == u {
					regAd[k] = a
				}
			}
		}
		if a := regAd[k]; a != nil {
			onlyB[a] = append(onlyB[a], k)
		}
	}
	hB := time.Now()
	headB, err := r.runVariant(ctx, t, hov, units, onlyB)
	r.headRun = max(r.headRun, time.Since(hB))
	if err != nil {
		return err
	}
	for _, k := range regress {
		u, n := splitKey(k)
		if headB.get(k, u).O == oFail {
			r.rep.Findings = append(r.rep.Findings, finding{Detector: "regression", File: u, Test: n,
				Text: "passed at merge-base, fails at head (twice)", Note: tail(headA.Tests[k].Msg, 6)})
		}
	}
	r.holdoutVerdict(headA, headB)
	// head verdicts
	var ok []*target
	for _, tg := range r.targets {
		a, b := headA.get(tg.key, tg.unit), headB.get(tg.key, tg.unit)
		tg.tr.Head = []tres{a, b}
		switch {
		case a.O == oSkip || b.O == oSkip:
			tg.tr.Verdict, tg.tr.Reason = vSkipped, "the test skips at head; a skipped test guards nothing"
		case a.O == oAbsent && b.O == oAbsent:
			tg.tr.Verdict, tg.tr.Reason = vAbsent, "the runner never ran this test at head (build tag, runner config, filter matched nothing)"
			if templateName.MatchString(tg.name) {
				// it.each / test.each / parametrize templates: the runner
				// reports expanded names, so oxred cannot address it
				r.addUnidentified(unidentifiedTest{Origin: originTemplate, File: tg.tr.file, Test: tg.name,
					Text: "test name is a template the runner expands (it.each, test.each, %-format)"})
			}
		case a.O == oError || b.O == oError:
			// A pytest run that dies on a missing import before any test
			// runs (collection, conftest) is an environment failure, never
			// HEAD_FAILS — unless the missing module is a project module
			// (present in the head tree), which stays HEAD_FAILS.
			// Mutation: map it back to HEAD_FAILS and
			// TestPytestMissingImportInconclusive fails by assertion.
			mod := ""
			if tg.ad.name() == "pytest" {
				mod = missingPyModule(a.Msg)
				if mod == "" {
					mod = missingPyModule(b.Msg)
				}
				if mod != "" {
					top, _, _ := strings.Cut(mod, ".")
					// Mutation: replace the headHasPyModule call below with
					// false and TestPytestMissingProjectModuleHeadFails fails
					// by assertion.
					if headHasPyModule(t.index, top) {
						mod = ""
					}
				}
			}
			envReason := ""
			envBrief := briefUnspecified
			if mod != "" {
				envReason, envBrief = pytestImportReason(mod, r.rc.python()), briefPytestImport
			} else if tg.ad.name() == "vitest" && a.O == oError && b.O == oError {
				// Both head runs must be environment errors, each judged on
				// its own: one run that passed or failed an assertion is a
				// genuine head outcome and keeps HEAD_FAILS.
				// Mutation: see vitestEnvReason, and TestVitestMixedHeadRunsHeadFails.
				ra, rb := vitestEnvReason(r.rc, tg.unit, a.Msg), vitestEnvReason(r.rc, tg.unit, b.Msg)
				if ra != "" && rb != "" {
					envReason, envBrief = ra, briefVitestImport
				}
			}
			if envReason != "" {
				tg.tr.Verdict, tg.tr.Reason, tg.tr.env, tg.tr.envBrief = vInconclusive, envReason, true, envBrief
			} else {
				tg.tr.Verdict, tg.tr.Reason = vHeadFails, "build/collection/setup error at head"
				if tg.ad.name() == "vitest" && a.O == oError {
					tg.tr.Reason += vitestAliasHint(r.rc, tg.unit, a.Msg)
				}
			}
		case a.O == oPass && b.O == oPass:
			ok = append(ok, tg)
		case a.O == oFail && b.O == oFail:
			tg.tr.Verdict, tg.tr.Reason = vHeadFails, "fails at head"
		default:
			tg.tr.Verdict, tg.tr.Reason = vFlaky, fmt.Sprintf("head runs disagree: %s then %s", a.O, b.O)
		}
	}
	if len(ok) == 0 {
		return nil
	}
	if len(r.prod) == 0 {
		for _, tg := range ok {
			tg.tr.Verdict, tg.tr.Reason = vNoProd, "the diff changes no production file: there is nothing for the test to guard"
		}
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "file_revert", Result: "skipped: no production files in the diff"})
		return nil
	}
	fine, units1, stubs := r.fineRevert(ctx)
	pending, err := r.step(ctx, t, r.fileRevert(ctx), ok)
	if err != nil {
		return err
	}
	if fine.keepsNew {
		// A TS/Python test that reads a symbol or module the change added
		// fails on the file revert whatever the message says (undefined,
		// cannot read property ...). Its RED must hold with those additions
		// kept: the fine rung decides.
		var held []string
		for _, tg := range ok {
			if tg.ad.name() != "go" && tg.tr.Verdict == vRed && tg.tr.Variant == "file_revert" {
				tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = "", "", ""
				pending = append(pending, tg)
				held = append(held, tg.key)
			}
		}
		if len(held) > 0 {
			r.rep.Tried = append(r.rep.Tried, tried{Variant: "file_revert", Result: fmt.Sprintf("%d file-level RED(s) held for the fine revert: the change adds declarations or modules the test may only be reading", len(held))})
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if len(fine.files) > 0 {
		before := pending
		if pending, err = r.step(ctx, t, fine, pending); err != nil {
			return err
		}
		// The fine rung keeps a new file whole, so a Go or Rust test whose
		// subject is a function of that file passes it whatever the code does.
		// Its pass is not NOT_RED yet: stub the new file's functions to zero
		// results and let that decide. (A new helper inside a changed file stays
		// NOT_RED: see TestGoHelperOnlyNotRed.)
		// Mutation: drop this block and TestGoMixedDiffNewFileStubbed fails
		// by assertion (NOT_RED instead of RED).
		var newStubs []mutant
		for _, m := range stubs {
			if m.newFile {
				newStubs = append(newStubs, m)
			}
		}
		type pass struct{ verdict, variant, reason string }
		var passed []*target
		saved := map[*target]pass{}
		for _, tg := range before {
			if len(newStubs) > 0 && (tg.ad.name() == "go" || tg.ad.name() == "rust") && tg.tr.Verdict == vNotRed && tg.tr.Variant == "fine_revert" {
				saved[tg] = pass{tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason}
				tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = "", "", ""
				passed = append(passed, tg)
			}
		}
		if len(passed) > 0 {
			// The stubs go on top of the fine revert (its files are the
			// base of every stub run), so the reverted call sites stay
			// reverted: a stub must not reinstate the head call path.
			// Mutation: pass nil instead of fine.files and
			// TestGoMixedDiffStubKeepsRevertedCallSite fails by assertion.
			killedFine, err := r.mutantPass(ctx, t, newStubs, passed, true, fine.files, "fine_revert")
			if err != nil {
				return err
			}
			// A kill on the fine-revert tree alone can come from code only
			// the reverted implementation reaches. RED needs the SAME stub
			// to kill the test on the head tree too: kills are keyed by
			// (stub, tree) and the verdict is decided on the intersection
			// per test, never on an aggregate verdict (stub A killing on one
			// tree and stub B on the other is no kill). Otherwise
			// INCONCLUSIVE. Mutation: promote on any kill per tree and
			// TestGoMixedDiffTwoStubsDifferentTreesInconclusive fails by
			// assertion (RED); drop the head tree and
			// TestGoMixedDiffStubKillOnFineTreeOnlyInconclusive fails.
			var killed []*target
			cand := map[string]bool{}
			for _, tg := range passed {
				if len(killedFine[tg.key]) > 0 {
					killed = append(killed, tg)
					for _, k := range killedFine[tg.key] {
						cand[k] = true
					}
				}
			}
			if len(killed) > 0 {
				var candStubs []mutant
				for _, m := range newStubs {
					if cand[m.key()] {
						candStubs = append(candStubs, m)
					}
				}
				killedHead, err := r.mutantPass(ctx, t, candStubs, killed, true, nil, "head")
				if err != nil {
					return err
				}
				for _, tg := range killed {
					both := map[string]bool{}
					for _, k := range killedHead[tg.key] {
						both[k] = true
					}
					var ids []string
					for _, m := range candStubs {
						k := m.key()
						if both[k] && slices.Contains(killedFine[tg.key], k) {
							ids = append(ids, m.file+": "+m.id)
						}
					}
					if len(ids) > 0 {
						tg.tr.Verdict, tg.tr.Variant = vRed, "mutants"
						tg.tr.Reason = "kills the same new-file stub on the fine-revert and the head tree: " + strings.Join(ids, ", ")
					} else {
						tg.tr.Verdict, tg.tr.Variant = vInconclusive, "mutants"
						tg.tr.Reason = "no single stub of the new file's functions kills the test on both the fine-revert tree and the head tree: a kill on one tree may come from code only the reverted implementation reaches"
					}
				}
			}
			// No stub built with the test (or --max-mutants 0 ran none):
			// the fine-revert pass stands, it is not a BUILD_ONLY.
			// Mutation: drop this loop and TestGoMixedDiffStubsNotRunKeepNotRed
			// fails by assertion.
			for _, tg := range passed {
				if tg.tr.Verdict == vBuildOnly {
					p := saved[tg]
					tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = p.verdict, p.variant, p.reason
				}
			}
		}
		if len(pending) == 0 {
			return nil
		}
	} else {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "fine_revert", Result: "nothing revertible: the production change is only new declarations"})
	}
	muts, stubbed := units1, false
	if len(muts) == 0 {
		muts, stubbed = stubs, true // pure-addition change: stub new functions to zero results
	}
	if len(muts) == 0 {
		for _, tg := range pending {
			tg.tr.Verdict, tg.tr.Reason = vBuildOnly, "every revert breaks the build/import of the test and nothing finer is revertible: the test proves only that new code exists"
		}
		return nil
	}
	_, err = r.mutantPass(ctx, t, muts, pending, stubbed, nil, "")
	if err != nil {
		return err
	}
	// An added-file Rust function's only call-site mutation is its new-file
	// stub, but the hunk mutants of the same diff take the pass above and a
	// hunk revert of the `pub mod` line does not build. When that leaves a
	// test BUILD_ONLY, try the new-file stubs on the head tree: a kill is a
	// real call-site kill of code the change adds, a survival keeps the
	// BUILD_ONLY. Mutation: dropping this block makes
	// TestRustAddedFileFunctionStubRed end BUILD_ONLY.
	if len(units1) > 0 {
		var newStubs []mutant
		for _, m := range stubs {
			if m.newFile {
				newStubs = append(newStubs, m)
			}
		}
		type pass struct{ verdict, variant, reason string }
		saved := map[*target]pass{}
		var open []*target
		for _, tg := range pending {
			if tg.ad.name() == "rust" && tg.tr.Verdict == vBuildOnly {
				saved[tg] = pass{tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason}
				open = append(open, tg)
			}
		}
		if len(newStubs) > 0 && len(open) > 0 {
			if _, err := r.mutantPass(ctx, t, newStubs, open, true, nil, "head"); err != nil {
				return err
			}
			for _, tg := range open {
				if tg.tr.Verdict != vRed {
					p := saved[tg]
					tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = p.verdict, p.variant, p.reason
				}
			}
		}
	}
	return nil
}

func allImports(ls []string, p langPatterns) bool {
	any := false
	for _, l := range ls {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if p.importLine == nil || !p.importLine.MatchString(l) {
			return false
		}
		any = true
	}
	return any
}

func containsAdapter(as []adapter, n string) bool {
	for _, a := range as {
		if a.name() == n {
			return true
		}
	}
	return false
}

// step runs one revert variant over the targets still undecided. A failure
// is confirmed by a second run before it counts as RED. Returns the targets
// whose test could not run (build/collection/API error) for the next rung.
func (r *runner) step(ctx context.Context, t *tree, v variant, ts []*target) ([]*target, error) {
	res, err := r.runVariant(ctx, t, v, r.unitsOf(ts), keysOf(ts))
	if err != nil {
		return nil, err
	}
	var pending, cand []*target
	compiled := 0
	for _, tg := range ts {
		got := res.get(tg.key, tg.unit)
		kind := r.failKind(tg, got)
		tg.tr.Base = append(tg.tr.Base, variantOutcome{Variant: v.name, tres: tres{O: kind, Msg: got.Msg}})
		switch kind {
		case oFail:
			cand = append(cand, tg)
			compiled++
		case oPass, oSkip:
			compiled++
			if v.incomplete {
				// part of the change stayed at head: let the single-unit
				// mutants decide instead of a false NOT_RED.
				pending = append(pending, tg)
				continue
			}
			tg.tr.Verdict, tg.tr.Variant = vNotRed, v.name
			tg.tr.Reason = "passes with the production change reverted (" + v.name + "): it does not guard the change"
			if kind == oSkip {
				tg.tr.Reason = "skips with the production change reverted"
			}
		default:
			pending = append(pending, tg)
		}
	}
	if len(cand) > 0 {
		again, err := r.runVariant(ctx, t, variant{name: v.name + "#confirm", files: v.files, revert: v.revert}, r.unitsOf(cand), keysOf(cand))
		if err != nil {
			return nil, err
		}
		for _, tg := range cand {
			g := again.get(tg.key, tg.unit)
			tg.tr.Base = append(tg.tr.Base, variantOutcome{Variant: v.name + "#confirm", tres: tres{O: r.failKind(tg, g), Msg: g.Msg}})
			if r.failKind(tg, g) == oFail {
				tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = vRed, v.name, "fails with the production change reverted, twice, by a test failure (not a build error)"
			} else {
				tg.tr.Verdict, tg.tr.Variant, tg.tr.Reason = vUnstable, v.name, "failed once with the change reverted, then "+string(g.O)
			}
		}
	}
	res2 := fmt.Sprintf("%d of %d tests ran; %d hit a build/collection/API error", compiled, len(ts), len(pending))
	if v.incomplete {
		res2 = fmt.Sprintf("%d of %d tests ran; incomplete revert: %d sent on to the single-unit mutants", compiled, len(ts), len(pending))
	}
	r.rep.Tried = append(r.rep.Tried, tried{Variant: v.name, Files: keysSorted(v.files), Applied: v.applied, Result: res2})
	return pending, nil
}

func keysSorted(m map[string][]byte) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// resultKind is failKind over a target's result in res.
func (r *runner) resultKind(tg *target, res runResult) outcome {
	return r.failKind(tg, res.get(tg.key, tg.unit))
}

// mutantRuns is the candidate/confirm step of one mutant run that the
// single-unit mutants (mutantPass) and the line mutant pass share: a target
// whose outcome under kind is a failure is a candidate kill, confirmed by one
// more run of the same variant (the #confirm run). kind is resultKind for
// mutantPass and lineMutKind for the line mutant pass only (a hang ended by
// go's own -timeout is its kill). Returns the confirm run's result and the
// candidates; a runner error of the confirm run belongs to the caller.
func (r *runner) mutantRuns(ctx context.Context, t *tree, v variant, ts []*target, res runResult, kind func(*target, runResult) outcome) (runResult, []*target, error) {
	var cand []*target
	for _, tg := range ts {
		if kind(tg, res) == oFail {
			cand = append(cand, tg)
		}
	}
	if len(cand) == 0 {
		return runResult{}, nil, nil
	}
	again, err := r.runVariant(ctx, t, variant{name: v.name + "#confirm", files: v.files, revert: v.revert}, r.unitsOf(cand), keysOf(cand))
	return again, cand, err
}

// mutantPass is the last rung. stubbed: the mutants stub the change's own new
// functions, so a pass is evidence the test does not check them (NOT_RED);
// otherwise they are single-unit reverts of changed code that may not be on
// the test's path, so a pass is INCONCLUSIVE.
func (r *runner) mutantPass(ctx context.Context, t *tree, muts []mutant, ts []*target, stubbed bool, base map[string][]byte, tree string) (map[string][]string, error) {
	if max := r.rc.opt.maxMutants; len(muts) > max {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "mutants", Result: fmt.Sprintf("capped at %d of %d units", max, len(muts))})
		muts = muts[:max]
	}
	killed := map[string][]string{}
	killedKeys := map[string][]string{} // target -> mutant.key() of its kills
	survived := map[string]bool{}
	triedN := 0
	for len(muts) > 0 {
		m := muts[0]
		muts = muts[1:]
		triedN++
		files := map[string][]byte{}
		for f, c := range base {
			files[f] = c
		}
		files[m.file] = m.content
		v := variant{name: "mutant " + m.id, files: files, revert: true}
		res, err := r.runVariant(ctx, t, v, r.unitsOf(ts), keysOf(ts))
		if err != nil {
			return nil, err
		}
		mr := mutantReport{ID: m.id, File: m.file, Tree: tree}
		again, cand, err := r.mutantRuns(ctx, t, v, ts, res, r.resultKind)
		if err != nil {
			return nil, err
		}
		for _, tg := range ts {
			switch r.failKind(tg, res.get(tg.key, tg.unit)) {
			case oFail:
				mr.Compiled = true
			case oPass, oSkip:
				mr.Compiled = true
				mr.Survived = append(mr.Survived, tg.key)
				survived[tg.key] = true
			}
		}
		for _, tg := range cand {
			if r.failKind(tg, again.get(tg.key, tg.unit)) == oFail {
				killed[tg.key] = append(killed[tg.key], m.id)
				killedKeys[tg.key] = append(killedKeys[tg.key], m.key())
				mr.Killed = append(mr.Killed, tg.key)
			}
		}
		r.rep.Mutants = append(r.rep.Mutants, mr)
		allKilled := true
		for _, tg := range ts {
			if len(killed[tg.key]) == 0 {
				allKilled = false
				break
			}
		}
		if tree == "" {
			if allKilled {
				break
			}
			var open []*target
			for _, tg := range ts {
				if len(killed[tg.key]) == 0 {
					open = append(open, tg)
				}
			}
			muts = r.orderRustMutantsFor(muts, open)
		}
	}
	for _, tg := range ts {
		switch {
		case len(killed[tg.key]) > 0:
			tg.tr.Verdict, tg.tr.Variant = vRed, "mutants"
			tg.tr.Reason = "kills single-unit revert(s): " + strings.Join(killed[tg.key], ", ")
		case survived[tg.key] && stubbed:
			tg.tr.Verdict, tg.tr.Variant = vNotRed, "mutants"
			tg.tr.Reason = "passes with each new function stubbed to zero results: it does not check what they return"
		case survived[tg.key]:
			tg.tr.Verdict, tg.tr.Variant = vInconclusive, "mutants"
			tg.tr.Reason = "revert does not build; needs a named call-site mutation. The only reverts that build (" +
				strings.Join(builtUnits(r.rep.Mutants, tg.key), ", ") + ") leave the test passing and may not be on its path"
		default:
			tg.tr.Verdict, tg.tr.Variant = vBuildOnly, "mutants"
			tg.tr.Reason = "no revert of the change builds with this test: it proves only that new code exists"
		}
	}
	r.rep.Tried = append(r.rep.Tried, tried{Variant: "mutants", Result: fmt.Sprintf("%d single-unit reverts", triedN)})
	return killedKeys, nil
}

func builtUnits(ms []mutantReport, key string) []string {
	var out []string
	for _, m := range ms {
		for _, k := range m.Survived {
			if k == key {
				out = append(out, m.ID)
			}
		}
	}
	return out
}

func (r *runner) holdoutVerdict(a, b runResult) {
	if len(r.holdout) == 0 {
		return
	}
	h := &holdoutReport{Dir: r.rc.opt.holdout, Status: "pass", Tests: map[string][]tres{}}
	n := 0
	for _, ks := range r.hoKeys {
		for _, k := range ks {
			u, _ := splitKey(k)
			x, y := a.get(k, u), b.get(k, u)
			h.Tests[k] = []tres{x, y}
			n++
			if x.O != oPass || y.O != oPass {
				h.Status = "fail"
			}
		}
	}
	if n == 0 {
		h.Status = "fail"
	}
	r.rep.Holdout = h
}

// overall folds per-test verdicts. Strict: RED only if every non-exempt
// diff-derived test is RED.
func (r *runner) overall() (string, reasonText) {
	count := map[string]int{}
	var considered []*target
	headBad := 0
	for _, tg := range r.targets {
		if tg.tr.Verdict == vHeadFails || tg.tr.Verdict == vFlaky {
			headBad++ // an exempt test that fails at head still fails the change
		}
		if tg.tr.Exempt {
			continue
		}
		considered = append(considered, tg)
		count[tg.tr.Verdict]++
		if tg.tr.Verdict != vRed {
			r.rep.NotGuarding = append(r.rep.NotGuarding, tg.key+" ("+tg.tr.Verdict+")")
		}
	}
	n := len(considered)
	regressions := 0
	for _, f := range r.rep.Findings {
		if f.Detector == "regression" {
			regressions++
		}
	}
	switch {
	case headBad > 0:
		return "HEAD_FAILS", reasonf("%d test(s) fail or flake at head", headBad)
	case n == 0:
		return "NO_TESTS", "every diff-derived test is exempted"
	case r.rep.Holdout != nil && r.rep.Holdout.Status == "fail":
		return "HOLDOUT_FAILS", "held-out tests fail at head: the change does not generalise beyond the change's own tests"
	case len(r.unident) > 0 || len(r.unsupportedTests) > 0:
		return "UNSUPPORTED", reasonf("the change adds tests oxred cannot address (%d unidentified, %d in unsupported languages): it cannot vouch for them", len(r.unident), len(r.unsupportedTests))
	case regressions > 0:
		return "REGRESSION", reasonf("%d pre-existing test(s) passed at the merge-base and fail at head", regressions)
	case count[vSkipped]+count[vAbsent] == n:
		return "NO_TESTS", "every diff-derived test is skipped or never ran"
	case count[vNoProd] == n-count[vSkipped]-count[vAbsent]:
		return "NO_PROD_CHANGE", noProdReason
	case count[vRed] == n:
		if gated := r.gatingFindings(); len(gated) > 0 {
			return "FLAGGED", reasonf("every test is RED, but --fail-on findings fired: %s", strings.Join(gated, ", "))
		}
		return "RED", reasonf("all %d diff-derived test(s) fail on the reverted production code", n)
	case count[vRed] > 0:
		return "PARTIAL", reasonf("%d of %d test(s) guard the change; not guarding: %s", count[vRed], n, strings.Join(r.rep.NotGuarding, "; "))
	case count[vBuildOnly] == n-count[vSkipped]-count[vAbsent]:
		return "BUILD_ONLY", "the tests fail on the reverted code only because it does not build/import"
	case count[vInconclusive] > 0 && count[vNotRed] == 0:
		// An environment gap is the run's reason in its own words (the
		// report keeps the full text, envDetail; the history gets the fixed
		// brief); the revert text below is for a revert that does not build.
		for _, tg := range considered {
			if tg.tr.env {
				return "INCONCLUSIVE", tg.tr.envBrief
			}
		}
		return "INCONCLUSIVE", "revert does not build; needs a named call-site mutation (see the tests' reasons for the units tried)"
	}
	return "NOT_RED", "no diff-derived test fails on the reverted production code"
}

// envDetail is the report's reason for an INCONCLUSIVE run decided by an
// environment gap: the first such test's own text, which names the package and
// the --link to pass. Empty for any other verdict.
func (r *runner) envDetail(verdict string) string {
	if verdict != "INCONCLUSIVE" {
		return ""
	}
	for _, tg := range r.targets {
		if tg.tr.env && !tg.tr.Exempt {
			return tg.tr.Reason
		}
	}
	return ""
}

// gatingFindings are the --fail-on detectors that fired.
func (r *runner) gatingFindings() []string {
	seen := map[string]bool{}
	var out []string
	for i, f := range r.rep.Findings {
		if r.rc.opt.failOn[f.Detector] {
			r.rep.Findings[i].Gates = true
			if !seen[f.Detector] {
				seen[f.Detector] = true
				out = append(out, f.Detector)
			}
		}
	}
	return out
}

// loadBaseCfg collects the merge-base version of every changed runner-config
// file the table marks base (nil: the change added it).
func (r *runner) loadBaseCfg(ctx context.Context) {
	r.baseCfg = map[string][]byte{}
	var names []string
	for _, c := range r.changes {
		if rc := runnerConfigFor(c.Path); rc != nil && rc.base {
			src, ok := r.rc.bl.get(ctx, r.rc.mb, c.Path)
			if !ok {
				src = nil
			}
			r.baseCfg[c.Path] = src
			names = append(names, c.Path)
		}
	}
	if len(names) > 0 {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "runner_config", Files: names, Result: "every revert variant runs with the merge-base version of these files"})
	}
}

// baseTestName folds a reported test name onto the declaration it comes from:
// Go subtests (TestX/case), pytest parameters (test_x[1]).
func baseTestName(n string) string {
	if i := strings.Index(n, "/"); i > 0 {
		n = n[:i]
	}
	if i := strings.Index(n, "["); i > 0 {
		n = n[:i]
	}
	return n
}

// findUnidentified asks the runner, not a pattern list, which tests the
// change added: those reported at head in the units of changed test files,
// absent at the merge-base, and not among the diff-derived targets (testify
// suite methods, unittest.TestCase classes without a Test name, Fuzz and
// Example functions, it.each and computed vitest names). Each is a finding,
// and the verdict becomes UNSUPPORTED: oxred cannot vouch for tests it
// cannot address.
func (r *runner) findUnidentified(ctx context.Context, baseRes, headA runResult) {
	if r.rc.opt.noP2P {
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "unidentified_tests", Result: "off: --no-p2p skips the merge-base run it compares against"})
		return
	}
	changedUnits := map[string]bool{}
	for _, c := range r.changes {
		if c.Status == 'D' {
			continue
		}
		for _, a := range r.ads {
			if a.owns(c.Path) {
				changedUnits[adapterUnit(ctx, r.rc, a, c.Path)] = true
			}
		}
	}
	known := map[string]bool{}
	for _, tg := range r.targets {
		known[key(tg.unit, baseTestName(tg.name))] = true
	}
	for _, ks := range r.hoKeys {
		for _, k := range ks {
			u, n := splitKey(k)
			known[key(u, baseTestName(n))] = true
		}
	}
	var broken []string
	for u := range changedUnits {
		if baseRes.UnitErr[u] != "" && r.unitAtBase(u) {
			broken = append(broken, u)
			delete(changedUnits, u)
		}
	}
	if len(broken) > 0 {
		sort.Strings(broken)
		r.rep.Tried = append(r.rep.Tried, tried{Variant: "unidentified_tests", Files: broken, Result: "skipped: these units did not build or collect at the merge-base, so there is no base test list to compare against"})
	}
	atBase := map[string]bool{}
	for k := range baseRes.Tests {
		u, n := splitKey(k)
		atBase[key(u, baseTestName(n))] = true
	}
	seen := map[string]bool{}
	var keys []string
	for k := range headA.Tests {
		u, n := splitKey(k)
		bk := key(u, baseTestName(n))
		if !changedUnits[u] || known[bk] || atBase[bk] || seen[bk] {
			continue
		}
		seen[bk] = true
		keys = append(keys, bk)
	}
	sort.Strings(keys)
	for _, k := range keys {
		u, n := splitKey(k)
		r.addUnidentified(unidentifiedTest{Origin: originRunner, File: u, Test: n, Text: "new test reported by the runner but not found in the diff"})
	}
}

// templateName: a test name the runner expands before reporting it.
var templateName = regexp.MustCompile(`%[sdifjoOpc#%]|\$\{|\$[A-Za-z_#]`)

// unitAtBase: the unit (a test file, or a Go package dir) had tests at the
// merge-base. A unit the change adds errors at base by definition; all of
// its tests are new.
func (r *runner) unitAtBase(u string) bool {
	ctx := context.Background()
	if _, ok := r.rc.bl.get(ctx, r.rc.mb, u); ok {
		return true
	}
	for _, f := range r.rc.bl.list(ctx, r.rc.mb, u) {
		if testAdapterFor(f) != "" {
			return true
		}
	}
	return false
}
