// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// typescriptFallbackVersion is the pinned TypeScript with the stable JS
// compiler API, installed once into the user cache when the checked repo's
// TypeScript has none. selftest.sh's TYPESCRIPT_VERSION is compared to it.
const typescriptFallbackVersion = "6.0.3"

// typescriptInstallTimeout bounds the one npm install: the run's own context
// may end it sooner, and a slow registry must not hold a Vitest run open.
const typescriptInstallTimeout = 3 * time.Minute

// typescriptFallback is the root passed to scripts/tsparse.cjs as the fallback
// (a dir whose node_modules holds typescript), or "" when none is available. A
// var so the self-tests can use the TypeScript 6 ./selftest.sh already cached.
var typescriptFallback = cacheTypescriptFallback

// cacheTypescriptFallback returns the cached pinned install, installing it
// once with npm when missing. It never touches the target repo. Any failure
// (no npm, no network, no user cache) means no fallback: the parse then
// reports exactly what it would have without the feature.
func cacheTypescriptFallback(ctx context.Context) string {
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(base, "oxred", "typescript-"+typescriptFallbackVersion)
	if !typescriptFallbackReady(dir) {
		if err := installTypescriptFallback(ctx, dir); err != nil {
			return ""
		}
	}
	if !typescriptFallbackReady(dir) {
		return ""
	}
	return dir
}

// typescriptFallbackReady: the install has the TypeScript compiler entry, not
// merely a package.json an interrupted install may have left behind.
func typescriptFallbackReady(dir string) bool {
	return fileExists(filepath.Join(dir, "node_modules", "typescript", "lib", "typescript.js"))
}

// installTypescriptFallback installs into a temporary sibling of dir and only
// renames the finished tree into place: an interrupted install leaves no dir
// that later runs would mistake for a complete one. A failed install removes
// its temp dir. A stale dir from an older, non-atomic install is replaced.
func installTypescriptFallback(ctx context.Context, dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if fileExists(dir) {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+"-")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(tmp)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, typescriptInstallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "npm", "install", "--prefix", tmp, "--no-save", "--ignore-scripts", "typescript@"+typescriptFallbackVersion)
	if err := cmd.Run(); err != nil {
		return err
	}
	if !typescriptFallbackReady(tmp) {
		return fmt.Errorf("npm install typescript@%s left no lib/typescript.js", typescriptFallbackVersion)
	}
	if err := os.Rename(tmp, dir); err != nil {
		// A concurrent run may have published a usable dir while this one
		// installed; its tree is as good as ours.
		if typescriptFallbackReady(dir) {
			return nil
		}
		return err
	}
	published = true
	return nil
}
