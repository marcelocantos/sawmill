// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/fdusage"
	"github.com/marcelocantos/sawmill/paths"
)

func fdRepo(t *testing.T, files int) string {
	t.Helper()
	root := t.TempDir()
	for i := range files {
		src := fmt.Sprintf("package main\n\nfunc f%d() {}\n", i)
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d.go", i)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return root
}

func openFDs(t *testing.T) int {
	t.Helper()
	n, err := fdusage.Count()
	if err != nil {
		t.Skipf("descriptor counting unavailable: %v", err)
	}
	return n
}

// A whole load and close, as pool eviction does it, leaves nothing open:
// watcher, store, git index and language servers together.
func TestLoadCloseDoesNotAccumulateDescriptors(t *testing.T) {
	root := fdRepo(t, 30)
	cycle := func() {
		m, err := Load(root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if err := m.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	cycle()
	before := openFDs(t)
	for range 5 {
		cycle()
	}
	deadline := time.Now().Add(5 * time.Second)
	for openFDs(t) > before+8 {
		if time.Now().After(deadline) {
			t.Fatalf("descriptors after 5 load/close cycles = %d, was %d", openFDs(t), before)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A tree that does not fit the descriptor budget loads without a watcher, says
// so, and still answers with current bytes.
func TestLoadOverDescriptorBudgetDegradesVisibly(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("inotify costs no descriptor per file")
	}
	root := fdRepo(t, 200)

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	low := old
	// Room for the store and git index, not for 200 watched files in the
	// three quarters of the limit that watching may use.
	low.Cur = uint64(openFDs(t)) + 80
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old) })

	m, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	if m.WatchFailure() == nil {
		t.Fatal("Unwatched is empty, want the reason the tree is not watched")
	}
	added := filepath.Join(root, "added.go")
	if err := os.WriteFile(added, []byte("package main\n\nfunc lateArrival() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warnings, err := m.Refresh(); err != nil || len(warnings) != 0 {
		t.Fatalf("Refresh: %v, warnings %v", err, warnings)
	}
	found, err := m.FindSymbols("lateArrival", "")
	if err != nil {
		t.Fatalf("FindSymbols: %v", err)
	}
	if len(found) != 1 {
		t.Errorf("symbols after Refresh = %d, want 1", len(found))
	}
}

func TestLoadDropsOfflineDeletions(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "gone.go")
	if err := os.WriteFile(gone, []byte("package p\nfunc OfflineDeletion() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if n := m.FileCount(); n != 1 {
		t.Fatalf("initial file count = %d, want 1", n)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	reopened, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if n := reopened.FileCount(); n != 0 {
		t.Fatalf("file count after offline deletion = %d, want 0", n)
	}
}

func TestRefreshRetriesFailedIndexWrite(t *testing.T) {
	root := t.TempDir()
	m, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	db, err := sql.Open("sqlite", paths.StorePath(root))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER block_index BEFORE INSERT ON files BEGIN SELECT RAISE(ABORT, 'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	// Library files are indexed by Refresh but deliberately unwatched.
	dir := filepath.Join(root, "node_modules")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "late.js")
	if err := os.WriteFile(path, []byte("export function RetryIndex() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warnings, err := m.Refresh(); err != nil || len(warnings) != 1 ||
		!strings.Contains(warnings[0], path) || !strings.Contains(warnings[0], "blocked") {
		t.Errorf("Refresh: error %v, warnings %v; want one warning about %s", err, warnings, path)
	}
	if n := m.FileCount(); n != 0 {
		t.Fatalf("file count during failed write = %d, want 0", n)
	}
	if _, err := db.Exec("DROP TRIGGER block_index"); err != nil {
		t.Fatal(err)
	}
	if warnings, err := m.Refresh(); err != nil || len(warnings) != 0 {
		t.Fatalf("Refresh: %v, warnings %v", err, warnings)
	}
	if n := m.FileCount(); n != 1 {
		t.Fatalf("file count after SQLite recovered = %d, want 1", n)
	}
}
