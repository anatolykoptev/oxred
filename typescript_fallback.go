// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

// typescriptFallbackVersion is the pinned TypeScript with the stable JS
// compiler API, installed once into the user cache when the checked repo's
// TypeScript has none. selftest.sh's TYPESCRIPT_VERSION is compared to it.
const typescriptFallbackVersion = "6.0.3"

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
	if !fileExists(filepath.Join(dir, "node_modules", "typescript", "package.json")) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ""
		}
		cmd := exec.CommandContext(ctx, "npm", "install", "--prefix", dir, "--no-save", "--ignore-scripts", "typescript@"+typescriptFallbackVersion)
		if err := cmd.Run(); err != nil {
			return ""
		}
	}
	if !fileExists(filepath.Join(dir, "node_modules", "typescript", "package.json")) {
		return ""
	}
	return dir
}
