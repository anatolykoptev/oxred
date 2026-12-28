// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A different cp earlier on PATH must not disable the system clone path.
func TestCopyLinkUsesSystemCP(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "seed"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	dst := filepath.Join(t.TempDir(), "copy")
	if err := copyLink(t.Context(), src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "seed")); err != nil || string(b) != "original" {
		t.Fatalf("copied seed = %q, err = %v", b, err)
	}
}
