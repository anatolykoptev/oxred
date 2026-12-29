// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Tree cleanliness without git in the clone. Test code can write anything
// under the clone, its .git included, so after the first test runs oxred
// never starts git there: a planted core.fsmonitor, core.pager, diff.external,
// filter driver or [include] would run as the user, outside the sandbox. The
// expected state is the head tree listed from the caller's repo; the clone is
// compared to it by hashing its files, and untracked files are matched
// against head's .gitignore files in a private repo test code cannot write.

// idxEntry is one path of the head tree.
type idxEntry struct {
	mode, oid string
}

func (e idxEntry) regular() bool {
	return e.mode == "100644" || e.mode == "100755"
}

// loadIndex lists the head tree from the caller's repo (not the clone).
func loadIndex(ctx context.Context, repo, head string) (map[string]idxEntry, error) {
	b, err := gitCmd(ctx, repo, "ls-tree", "-r", "-z", "--full-tree", head)
	if err != nil {
		return nil, err
	}
	idx := map[string]idxEntry{}
	for _, rec := range strings.Split(strings.TrimRight(string(b), "\x00"), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta) // mode type oid
		if len(f) != 3 {
			continue
		}
		idx[path] = idxEntry{mode: f[0], oid: f[2]}
	}
	return idx, nil
}

// blobID is git's object id of a blob with content c.
func blobID(c []byte, oidLen int) string {
	var h hash.Hash = sha1.New()
	if oidLen == 64 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(c))
	h.Write(c)
	return hex.EncodeToString(h.Sum(nil))
}

func fileBlobID(p string, oidLen int) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	var h hash.Hash = sha1.New()
	if oidLen == 64 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", fi.Size())
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// matches reports whether the file at full is the head tree's entry e.
func matches(full string, e idxEntry) bool {
	fi, err := os.Lstat(full)
	if err != nil {
		return false
	}
	switch {
	case e.mode == "120000":
		if fi.Mode()&os.ModeSymlink == 0 {
			return false
		}
		target, err := os.Readlink(full)
		return err == nil && blobID([]byte(target), len(e.oid)) == e.oid
	case e.regular():
		if !fi.Mode().IsRegular() || (fi.Mode()&0o100 != 0) != (e.mode == "100755") {
			return false
		}
		id, err := fileBlobID(full, len(e.oid))
		return err == nil && id == e.oid
	}
	return true
}

// clean lists what differs from the head tree, in git status style:
// "M path", "D path", "?? path". Files ignored by head's .gitignore files and
// the --link copies are not reported.
func (t *tree) clean(ctx context.Context) ([]string, error) {
	var dirty, untracked []string
	seen := map[string]bool{}
	err := filepath.WalkDir(t.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == t.dir {
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, t.dir+string(filepath.Separator)))
		if rel == ".git" || t.isLinked(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		keys := t.lookup(rel)
		if d.IsDir() {
			if len(keys) > 0 && t.index[keys[0]].mode == "160000" { // submodule: not checked out here
				seen[keys[0]] = true
				return filepath.SkipDir
			}
			return nil
		}
		if len(keys) == 0 {
			untracked = append(untracked, rel)
			return nil
		}
		ok := false
		for _, k := range keys { // paths differing only in case share one file here
			seen[k] = true
			ok = ok || matches(p, t.index[k])
		}
		if !ok {
			dirty = append(dirty, "M "+rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for p, e := range t.index {
		if !seen[p] && e.mode != "160000" {
			dirty = append(dirty, "D "+p)
		}
	}
	if len(untracked) > 0 {
		u, err := t.untrackedDirty(ctx, untracked)
		if err != nil {
			return nil, err
		}
		dirty = append(dirty, u...)
	}
	return dirty, nil
}

// untrackedDirty: the untracked paths that head's .gitignore files do not
// cover and that are not runner artifacts, in git status style.
func (t *tree) untrackedDirty(ctx context.Context, untracked []string) ([]string, error) {
	ign, err := t.ignored(ctx, untracked)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range untracked {
		if !ign[u] && !isCargoArtifact(u) {
			out = append(out, "?? "+u)
		}
	}
	return out, nil
}

// isCargoArtifact: an untracked Cargo.lock is what cargo writes when the repo
// does not commit one — oxred's pre-sandbox `cargo fetch` warm and the test
// run itself both produce it, so it is a runner artifact, not a test writing
// into the tree. (cargo's target/ dir never reaches the worktree: oxred points
// CARGO_TARGET_DIR at the run dir unless the caller set an absolute one, and
// Rust repos gitignore /target.)
func isCargoArtifact(rel string) bool {
	return filepath.Base(rel) == "Cargo.lock"
}

// lookup finds rel in the head tree. On a case-insensitive filesystem (the
// macOS default) git checks out vendor/x/Foo and vendor/x/foo into one dir,
// so the disk spelling may differ from the tracked one: match by folded case
// there, as git does with core.ignorecase.
func (t *tree) lookup(rel string) []string {
	if t.folded != nil {
		return t.folded[strings.ToLower(rel)]
	}
	if _, ok := t.index[rel]; ok {
		return []string{rel}
	}
	return nil
}

// detectCaseFold builds the folded index when dir's filesystem ignores case.
func (t *tree) detectCaseFold(dir string) error {
	probe := filepath.Join(dir, ".CaseProbe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return err
	}
	defer os.Remove(probe)
	if _, err := os.Stat(filepath.Join(dir, ".caseprobe")); err != nil {
		return nil // case-sensitive
	}
	t.folded = map[string][]string{}
	for p := range t.index {
		k := strings.ToLower(p)
		t.folded[k] = append(t.folded[k], p)
	}
	return nil
}

// initIgnore builds the private repo that answers check-ignore: head's
// .gitignore files at their paths, nothing else. It lives in the run dir's
// out/, which the sandbox does not let test code write.
func (t *tree) initIgnore(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := safeGit(ctx, dir, nil, "init", "-q"); err != nil {
		return err
	}
	for p := range t.index {
		if filepath.Base(p) != ".gitignore" {
			continue
		}
		c, ok := t.bl.get(ctx, t.head, p)
		if !ok {
			continue
		}
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(full, c, 0o600); err != nil {
			return err
		}
	}
	t.ign = dir
	return nil
}

func (t *tree) ignored(ctx context.Context, paths []string) (map[string]bool, error) {
	out := map[string]bool{}
	if t.ign == "" {
		return out, nil
	}
	in := []byte(strings.Join(paths, "\x00") + "\x00")
	b, err := safeGit(ctx, t.ign, in, "check-ignore", "--no-index", "-z", "--stdin")
	if err != nil && len(b) == 0 {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 { // nothing ignored
			return out, nil
		}
		return nil, err
	}
	for _, p := range strings.Split(strings.TrimRight(string(b), "\x00"), "\x00") {
		if p != "" {
			out[p] = true
		}
	}
	return out, nil
}

// safeGit runs git in a dir oxred owns, with no system or global config
// and no hooks or fsmonitor, whatever the caller's setup.
func safeGit(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Env = cleanEnv("GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if err != nil {
		return so.Bytes(), &gitErr{err: err, msg: strings.TrimSpace(se.String()), args: args}
	}
	return so.Bytes(), nil
}

type gitErr struct {
	err  error
	msg  string
	args []string
}

func (e *gitErr) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.args, " "), e.err, e.msg)
}

func (e *gitErr) Unwrap() error { return e.err }
