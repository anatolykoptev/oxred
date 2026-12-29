// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func gitCmd(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = cleanEnv("GIT_TERMINAL_PROMPT=0")
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	if err := cmd.Run(); err != nil {
		return so.Bytes(), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(se.String()))
	}
	return so.Bytes(), nil
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	b, err := gitCmd(ctx, dir, args...)
	return strings.TrimSpace(string(b)), err
}

// change is one path changed between merge-base and head.
type change struct {
	Path   string
	Status byte // A, M, D (renames are split: --no-renames)
}

func changedFiles(ctx context.Context, dir, base, head string) ([]change, error) {
	b, err := gitCmd(ctx, dir, "diff", "--name-status", "--no-renames", "-z", base, head)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	var out []change
	for i := 0; i+1 < len(parts); i += 2 {
		out = append(out, change{Path: parts[i+1], Status: parts[i][0]})
	}
	return out, nil
}

// hunk is one -U0 diff hunk; Old/New are line slices without newlines.
type hunk struct {
	OldStart, NewStart int
	Old, New           []string
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

func diffHunks(ctx context.Context, dir, base, head, path string) ([]hunk, error) {
	b, err := gitCmd(ctx, dir, "--literal-pathspecs", "diff", "-U0", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", base, head, "--", path)
	if err != nil {
		return nil, err
	}
	return parseHunks(string(b)), nil
}

func parseHunks(diff string) []hunk {
	var hs []hunk
	var cur *hunk
	for _, ln := range strings.Split(diff, "\n") {
		if m := hunkHeader.FindStringSubmatch(ln); m != nil {
			os, _ := strconv.Atoi(m[1])
			ns, _ := strconv.Atoi(m[3])
			hs = append(hs, hunk{OldStart: os, NewStart: ns})
			cur = &hs[len(hs)-1]
			continue
		}
		if cur == nil || ln == "" {
			continue
		}
		switch ln[0] {
		case '-':
			if !strings.HasPrefix(ln, "--- ") || len(cur.Old)+len(cur.New) > 0 {
				cur.Old = append(cur.Old, ln[1:])
			}
		case '+':
			if !strings.HasPrefix(ln, "+++ ") || len(cur.Old)+len(cur.New) > 0 {
				cur.New = append(cur.New, ln[1:])
			}
		}
	}
	return hs
}

// blobs caches `git show sha:path --`.
type blobs struct {
	repo string
	m    map[string][]byte
	ok   map[string]bool
}

func (b *blobs) get(ctx context.Context, sha, path string) ([]byte, bool) {
	k := sha + ":" + path
	if c, hit := b.m[k]; hit || b.ok[k] {
		return c, b.ok[k]
	}
	// End the revision list explicitly. Otherwise Git can interpret a
	// missing name like [id]/route.ts as a pathspec and succeed with no
	// output, which looks like a tracked empty file.
	out, err := gitCmd(ctx, b.repo, "show", k, "--")
	exists := err == nil
	b.m[k], b.ok[k] = out, exists
	return out, exists
}

func (b *blobs) list(ctx context.Context, sha, dir string) []string {
	out, err := gitOut(ctx, b.repo, "ls-tree", "--name-only", sha, dir+"/")
	if dir == "." || dir == "" {
		out, err = gitOut(ctx, b.repo, "ls-tree", "--name-only", sha)
	}
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// tree is the one throwaway clone at head (see isolate.go for why a clone,
// not a worktree); variants are written in place and restored. The caller's
// checkout is never touched.
type tree struct {
	repo, dir, head string
	links           []string // top-level names created by --link (untracked copies)
	touched         map[string]bool
	bl              *blobs
	index           map[string]idxEntry // head tree, listed from the caller's repo
	ign             string              // private check-ignore repo (see treeclean.go)
	folded          map[string][]string // lower-cased path -> tracked paths, on a case-insensitive filesystem
}

// newTree clones repo into dir (inside our run dir) sharing its object store,
// drops the origin remote (it names the caller's path) and checks out head.
// These are the only git commands ever run in the clone: they run before any
// test code. priv is a dir test code cannot write (the check-ignore repo).
func newTree(ctx context.Context, repo, dir, priv, head string, bl *blobs) (*tree, error) {
	if _, err := gitCmd(ctx, filepath.Dir(dir), "clone", "--quiet", "--shared", "--no-checkout", repo, dir); err != nil {
		return nil, err
	}
	if _, err := gitCmd(ctx, dir, "remote", "remove", "origin"); err != nil {
		return nil, err
	}
	if _, err := gitCmd(ctx, dir, "checkout", "--quiet", "--detach", head); err != nil {
		return nil, err
	}
	idx, err := loadIndex(ctx, repo, head)
	if err != nil {
		return nil, err
	}
	t := &tree{repo: repo, dir: dir, head: head, touched: map[string]bool{}, bl: bl, index: idx}
	if err := t.initIgnore(ctx, filepath.Join(priv, "ignore")); err != nil {
		return nil, err
	}
	if err := t.detectCaseFold(priv); err != nil {
		return nil, err
	}
	return t, nil
}

// link copies src into the clone as name (see copyLink): tests may write
// into it (vite caches) without reaching the caller's copy.
func (t *tree) link(ctx context.Context, name, src string) error {
	dst, err := t.safePath(name)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("--link %s: %s already exists in the tree (tracked?)", name, name)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	t.links = append(t.links, name)
	return copyLink(ctx, src, dst)
}

// safePath resolves a repo-relative path inside the tree and refuses one that
// escapes it or passes through a symlink (a test or the change itself could
// plant a link to make a revert write outside the tree).
func (t *tree) safePath(rel string) (string, error) {
	c := filepath.Clean(rel)
	if filepath.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q escapes the tree", rel)
	}
	cur := t.dir
	for _, seg := range strings.Split(c, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to write %s: %s is a symlink", rel, strings.TrimPrefix(cur, t.dir+"/"))
		}
	}
	return filepath.Join(t.dir, c), nil
}

// setHeadLink removes a head-only link for a revert (nil) or restores
// its exact Git blob. Neither operation follows or replaces the leaf.
// The target may be missing while other files are being restored.
func (t *tree) setHeadLink(p string, restore []byte) error {
	if _, err := t.safePath(filepath.Dir(p)); err != nil {
		return err
	}
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	target := string(restore)
	if restore == nil {
		target, err = root.Readlink(p)
		if err != nil {
			return err
		}
	}
	e := t.index[p]
	if e.mode != "120000" || blobID([]byte(target), len(e.oid)) != e.oid {
		return fmt.Errorf("unexpected link at %s", p)
	}
	if filepath.IsAbs(target) || filepath.Clean(target) != target {
		return fmt.Errorf("refusing link %s with a non-local or unclean target", p)
	}
	dest := filepath.Join(filepath.Dir(p), target)
	if _, err := t.safePath(dest); err != nil {
		return err
	}
	linkPath, targetDir := p, dest+"/"
	if t.folded != nil {
		linkPath, targetDir = strings.ToLower(linkPath), strings.ToLower(targetDir)
	}
	if dest == "." || strings.HasPrefix(linkPath, targetDir) || !t.trackedLinkTarget(dest) {
		return fmt.Errorf("refusing link %s without an independent tracked target", p)
	}
	if restore == nil {
		return root.Remove(p)
	}
	return root.Symlink(target, p)
}

// A file has its own index entry. A directory must contain at least one
// tracked plain file. A missing destination on disk can be temporary while
// a variant restores its files in map order.
func (t *tree) trackedLinkTarget(dest string) bool {
	if e, ok := t.index[dest]; ok {
		return e.regular()
	}
	prefix := dest + "/"
	for name, e := range t.index {
		if strings.HasPrefix(name, prefix) && e.regular() {
			return true
		}
	}
	return false
}

// apply writes files (nil content = delete) into the tree.
func (t *tree) apply(files map[string][]byte) error {
	for p, c := range files {
		if t.index[p].mode == "120000" {
			if c != nil {
				return fmt.Errorf("refusing to write %s: tracked symlink", p)
			}
			if err := t.setHeadLink(p, nil); err != nil {
				return err
			}
			t.touched[p] = true
			continue
		}
		full, err := t.safePath(p)
		if err != nil {
			return err
		}
		t.touched[p] = true
		if c == nil {
			if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, c, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// restore puts every touched path back to head and checks the tree is clean.
// It never runs git in the clone: test code can write the clone's .git
// (config keys such as core.fsmonitor, core.pager, diff.external or an
// [include] run commands), so cleanliness is judged by walking the files
// against the head tree listed from the caller's repo (see tree.clean).
func (t *tree) restore(ctx context.Context) error {
	for p := range t.touched {
		c, ok := t.bl.get(ctx, t.head, p)
		if t.index[p].mode == "120000" {
			if !ok || len(c) == 0 {
				return fmt.Errorf("missing head link %s", p)
			}
			if err := t.setHeadLink(p, c); err != nil {
				return err
			}
			continue
		}
		full, err := t.safePath(p)
		if err != nil {
			return err
		}
		// a test may have left a dir, link or FIFO here: never write through it
		if fi, err := os.Lstat(full); err == nil && !fi.Mode().IsRegular() {
			if err := os.Remove(full); err != nil {
				return fmt.Errorf("restore %s: %v", p, err)
			}
		}
		if !ok {
			_ = os.Remove(full)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, c, 0o644); err != nil {
			return err
		}
		if e, ok := t.index[p]; ok && e.mode == "100755" {
			_ = os.Chmod(full, 0o755)
		}
	}
	t.touched = map[string]bool{}
	dirty, err := t.clean(ctx)
	if err != nil {
		return err
	}
	if len(dirty) > 0 {
		sort.Strings(dirty)
		return fmt.Errorf("tree not clean after restore (a test wrote into the tree?): %s", strings.Join(dirty, "; "))
	}
	return nil
}

func (t *tree) isLinked(p string) bool {
	p = strings.TrimSuffix(p, "/")
	for _, l := range t.links {
		if p == l || strings.HasPrefix(p, l+"/") {
			return true
		}
	}
	return false
}
