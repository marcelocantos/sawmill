package forest

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestConfinePathRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		"../victim.py",
		"../../etc/cron.d/pwn",
		"sub/../../victim.py",
		"/etc/passwd",
		"/tmp/elsewhere/file.go",
	} {
		got, err := ConfinePath(root, p)
		if err == nil {
			t.Errorf("ConfinePath(root, %q) = %q, want an error: an unconfined write is a code execution primitive", p, got)
			continue
		}
		if !errors.Is(err, ErrEscapesRoot) {
			t.Errorf("ConfinePath(root, %q) error = %v, want ErrEscapesRoot", p, err)
		}
	}
}

func TestConfinePathAcceptsInsideRoot(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		"new_module.py",
		"pkg/sub/file.go",
		"./pkg/file.go",
		"a/../b.go",
		filepath.Join(root, "absolute_inside.go"),
	} {
		got, err := ConfinePath(root, p)
		if err != nil {
			t.Errorf("ConfinePath(root, %q) errored: %v", p, err)
			continue
		}
		if !filepath.IsAbs(got) {
			t.Errorf("ConfinePath(root, %q) = %q, want an absolute path", p, got)
		}
		rel, relErr := filepath.Rel(root, got)
		if relErr != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("ConfinePath(root, %q) = %q, which is outside root %q", p, got, root)
		}
	}
}

// TestConfinePathResolvesAgainstRootNotCWD is the quieter half of the
// defect: a relative path used to resolve against the process working
// directory, so a daemon-launched server wrote outside the project it had
// been pointed at, with no traversal involved at all.
func TestConfinePathResolvesAgainstRootNotCWD(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir()

	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	got, err := ConfinePath(root, "new_module.py")
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(got, cwd) {
		t.Errorf("ConfinePath resolved against the working directory (%q), not the bound root (%q)", cwd, root)
	}
}

// TestConfinePathRefusesSymlinkTunnel covers a symlink planted inside the
// tree: the textual path stays under root, but the write lands outside.
func TestConfinePathRefusesSymlinkTunnel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ")
	}
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if got, err := ConfinePath(root, "escape/file.go"); err == nil {
		t.Errorf("ConfinePath followed a symlink out of the tree to %q", got)
	}
}

func TestConfinePathRequiresARoot(t *testing.T) {
	if _, err := ConfinePath("", "file.go"); err == nil {
		t.Error("ConfinePath with no root returned nil; an unbound root must not default to the working directory")
	}
}

func TestConfineChangesRejectsAnyEscape(t *testing.T) {
	root := t.TempDir()
	changes := []FileChange{
		{Path: filepath.Join(root, "ok.go"), NewSource: []byte("package main")},
		{Path: "../victim.go", NewSource: []byte("package main")},
	}
	if err := ConfineChanges(root, changes); err == nil {
		t.Error("ConfineChanges accepted a change set containing an escaping path")
	}
}

// TestApplyWithBackupRefusesEscapingPath is the defence-in-depth
// assertion: whatever produced the change set, apply must not write
// outside the root. The victim's bytes must be untouched afterwards.
func TestApplyWithBackupRefusesEscapingPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	victim := filepath.Join(outside, "victim.go")
	const original = "package victim // untouched\n"
	if err := os.WriteFile(victim, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	// Original: nil is what codegen emits for a new file, which is also
	// what skips the staleness pre-flight for a path that does not exist.
	_, err := ApplyWithBackup(root, []FileChange{
		{Path: filepath.Join(outside, "planted.go"), Original: nil, NewSource: []byte("package pwn")},
	})
	if err == nil {
		t.Error("ApplyWithBackup wrote a file outside the project root")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "planted.go")); statErr == nil {
		t.Error("a file was created outside the project root")
	}

	got, readErr := os.ReadFile(victim)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != original {
		t.Errorf("victim file was modified: %q", got)
	}
}
