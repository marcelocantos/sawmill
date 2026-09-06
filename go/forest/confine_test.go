// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package forest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestConfinePathAcceptsPathsUnderRoot(t *testing.T) {
	root := t.TempDir()

	for _, in := range []string{
		"a.py",
		"pkg/sub/a.py",
		"./a.py",
		"pkg/../a.py",
		filepath.Join(root, "a.py"),
	} {
		got, err := ConfinePath(root, in)
		if err != nil {
			t.Errorf("ConfinePath(root, %q): unexpected error: %v", in, err)
			continue
		}
		if !filepath.IsAbs(got) {
			t.Errorf("ConfinePath(root, %q) = %q, want an absolute path", in, got)
		}
		if rel, err := filepath.Rel(root, got); err != nil || rel == ".." {
			t.Errorf("ConfinePath(root, %q) = %q, which is not under %q", in, got, root)
		}
	}
}

func TestConfinePathRejectsEscapes(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, in := range []string{
		"../victim.py",
		"pkg/../../victim.py",
		"..",
		filepath.Join(base, "victim.py"),
		"/etc/passwd",
		".", // the root itself is a directory, not a writable target
	} {
		got, err := ConfinePath(root, in)
		if err == nil {
			t.Errorf("ConfinePath(root, %q) = %q, want a rejection", in, got)
			continue
		}
		if !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("ConfinePath(root, %q): got %v, want ErrOutsideRoot", in, err)
		}
	}
}

// TestConfinePathRejectsSymlinkTunnel covers the case a plain lexical ".."
// check misses: a symlinked directory inside the root whose target is outside
// it. Every path component below the link resolves out of the tree.
func TestConfinePathRejectsSymlinkTunnel(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "proj")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if got, err := ConfinePath(root, "link/victim.py"); err == nil {
		t.Fatalf("ConfinePath(root, \"link/victim.py\") = %q, want a rejection", got)
	}
}

// TestConfinePathAcceptsSymlinkedRoot pins the inverse: a root that is itself
// reached through a symlink — every macOS t.TempDir() under /var is — must
// still match its own contents.
func TestConfinePathAcceptsSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := ConfinePath(link, "a.py"); err != nil {
		t.Errorf("relative path under a symlinked root: %v", err)
	}
	if _, err := ConfinePath(link, filepath.Join(real, "a.py")); err != nil {
		t.Errorf("absolute real path under a symlinked root: %v", err)
	}
}

// TestApplyWithBackupRejectsOutOfRootChange is the defence-in-depth half of
// ENT-001: whatever produced the change, apply must not rename a file outside
// the root — a new file carries no backup, so the overwrite is unrecoverable.
func TestApplyWithBackupRejectsOutOfRootChange(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	const victimContent = "IMPORTANT ORIGINAL CONTENT"
	victim := filepath.Join(base, "victim.py")
	if err := os.WriteFile(victim, []byte(victimContent), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ApplyWithBackup(root, []FileChange{{
		Path:      filepath.Join(root, "..", "victim.py"),
		Original:  nil,
		NewSource: []byte("pwned"),
	}})
	if err == nil {
		t.Fatal("ApplyWithBackup accepted an out-of-root change")
	}
	if !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("got %v, want ErrOutsideRoot", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != victimContent {
		t.Fatalf("external victim file was clobbered: %q", b)
	}
}
