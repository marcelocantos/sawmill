// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/scope"
	"github.com/marcelocantos/sawmill/store"
	"github.com/marcelocantos/sawmill/watcher"
)

// TestCrashMidFileIsReindexed is the 🎯T109 crash window. Aborting inside
// the file transaction must not leave a content-hash match with no symbols,
// and the next parse must index the file instead of skipping it.
func TestCrashMidFileIsReindexed(t *testing.T) {
	root := t.TempDir()
	corpus := filepath.Join(root, "corpus")
	if err := os.Mkdir(corpus, 0o755); err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(corpus, "a.go")
	body := []byte(`package corpus

import "fmt"

func Fn(n int) int {
	fmt.Println(n)
	return n
}

func G(n int) int {
	return Fn(n)
}
`)
	if err := os.WriteFile(srcPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(filepath.Join(root, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	crash := errors.New("crash")
	s.TestingAbortAfterFile(func() error { return crash })
	if err := indexWorkingFile(s, srcPath, info.ModTime(), scope.Owned, adapters.ForExtension("go"), true); !errors.Is(err, crash) {
		s.Close()
		t.Fatalf("incremental parse error = %v, want simulated crash", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = store.Open(filepath.Join(root, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	hash, err := s.CheckFile(srcPath, info.ModTime())
	if err != nil {
		t.Fatal(err)
	}
	if hash != "" {
		t.Fatalf("content hash %q survived the crash", hash)
	}
	n, err := s.FileCount()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("files = %d after crash, want 0", n)
	}

	if err := indexWorkingFile(s, srcPath, info.ModTime(), scope.Owned, adapters.ForExtension("go"), true); err != nil {
		t.Fatal(err)
	}
	hash, err = s.CheckFile(srcPath, info.ModTime())
	if err != nil {
		t.Fatal(err)
	}
	if hash != hashBytes(body) {
		t.Fatalf("reindex hash = %q, want %q", hash, hashBytes(body))
	}
	syms, err := s.SymbolsInFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, sym := range syms {
		names[sym.Name] = true
	}
	if !names["Fn"] || !names["G"] {
		t.Fatalf("symbols = %+v", syms)
	}
	ids, err := s.SymbolIDsByName("Fn", "function", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("Fn ids = %v", ids)
	}
	fnID := ids[0]
	hits, err := s.SearchCode("Fn", "function", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("fts hits = %+v", hits)
	}
	refs, err := s.ExpandReverse("Fn", "", "call")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].SrcName != "G" {
		t.Fatalf("refs = %+v", refs)
	}

	if err := indexWorkingFile(s, srcPath, info.ModTime(), scope.Owned, adapters.ForExtension("go"), true); err != nil {
		t.Fatal(err)
	}
	ids, err = s.SymbolIDsByName("Fn", "function", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != fnID {
		t.Fatalf("unchanged file was rewritten: id %d then %v", fnID, ids)
	}
}

// TestCrashMidFileKeepsPreviousVersion covers the update case: a file that is
// already indexed, edited, and then crashes mid-transaction must keep its
// previous symbols and hash (not become a hole), and the next parse must
// pick up the edit.
func TestCrashMidFileKeepsPreviousVersion(t *testing.T) {
	root := t.TempDir()
	corpus := filepath.Join(root, "corpus")
	if err := os.Mkdir(corpus, 0o755); err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(corpus, "a.go")
	v1 := []byte("package corpus\n\nfunc Old() int {\n\treturn 1\n}\n")
	v2 := []byte("package corpus\n\nfunc New() int {\n\treturn 2\n}\n\nfunc Extra() int {\n\treturn New()\n}\n")
	if err := os.WriteFile(srcPath, v1, 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(root, "store.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	startInfo, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := indexWorkingFile(s, srcPath, startInfo.ModTime(), scope.Owned, adapters.ForExtension("go"), true); err != nil {
		s.Close()
		t.Fatal(err)
	}

	// Edit the file and crash while indexing the edit.
	if err := os.WriteFile(srcPath, v2, 0o644); err != nil {
		s.Close()
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(srcPath, later, later); err != nil {
		s.Close()
		t.Fatal(err)
	}
	crash := errors.New("crash")
	s.TestingAbortAfterFile(func() error { return crash })
	if err := indexWorkingFile(s, srcPath, later, scope.Owned, adapters.ForExtension("go"), true); !errors.Is(err, crash) {
		s.Close()
		t.Fatalf("incremental parse error = %v, want simulated crash", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	syms, err := s.SymbolsInFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(syms) != 1 || syms[0].Name != "Old" {
		t.Fatalf("symbols after crash = %+v, want only Old", syms)
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := s.CheckFile(srcPath, info.ModTime())
	if err != nil {
		t.Fatal(err)
	}
	if hash != "" {
		t.Fatalf("stored mtime already matches the edit (hash %q); the next parse would skip it", hash)
	}

	if err := indexWorkingFile(s, srcPath, later, scope.Owned, adapters.ForExtension("go"), true); err != nil {
		t.Fatal(err)
	}
	syms, err = s.SymbolsInFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, sym := range syms {
		names[sym.Name] = true
	}
	if names["Old"] || !names["New"] || !names["Extra"] {
		t.Fatalf("symbols after reindex = %+v", syms)
	}
}

// A debounced event can arrive after the walk has evicted an obsolete name.
// Submit it to the manager and inspect the store without letting a second
// walk hide a bad reinsertion.
func TestLateFileEventCannotRestoreExcludedPath(t *testing.T) {
	for _, change := range []string{"symlink-parent", "case-renamed-parent", "parent-is-file"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			fixture := t.TempDir()
			root := filepath.Join(fixture, "project")
			pkg := filepath.Join(root, "pkg")
			path := filepath.Join(pkg, "widget.go")
			if err := os.MkdirAll(pkg, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("package p\nfunc Widget() {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			classifier, err := scope.New(root)
			if err != nil {
				t.Fatal(err)
			}
			s, err := store.Open(filepath.Join(fixture, "store.db"))
			if err != nil {
				t.Fatal(err)
			}
			events := make(chan watcher.FileEvent)
			m := &CodebaseModel{
				Root: root, Store: s, Scope: classifier, events: events,
				reindex: make(chan func()), done: make(chan struct{}), stopped: make(chan struct{}),
			}
			go m.runManager()
			t.Cleanup(func() { _ = m.Close() })
			assertPaths := func(want ...string) {
				t.Helper()
				tracked, err := s.TrackedFiles()
				if err != nil || !slices.Equal(tracked, want) {
					t.Fatalf("tracked paths = %v, error %v; want %v", tracked, err, want)
				}
			}
			if warnings, err := m.Refresh(); err != nil || len(warnings) != 0 {
				t.Fatalf("initial refresh: %v, warnings %v", err, warnings)
			}
			assertPaths(path)

			var want []string
			outside := filepath.Join(fixture, "outside")
			switch change {
			case "symlink-parent", "parent-is-file":
				if err := os.Rename(pkg, outside); err != nil {
					t.Fatal(err)
				}
				if change == "symlink-parent" {
					if err := os.Symlink(outside, pkg); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(pkg, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			case "case-renamed-parent":
				current := filepath.Join(root, "Pkg")
				if err := os.Rename(pkg, current); err != nil {
					t.Fatal(err)
				}
				want = []string{filepath.Join(current, "widget.go")}
			}

			// Seed a row unknown to the refresh baseline, as a surviving
			// row from an older index or an independent indexing path.
			unseen := filepath.Join(root, "offline.go")
			if err := s.UpsertFile(unseen, "go", time.Now(), "", nil, "owned"); err != nil {
				t.Fatal(err)
			}
			if warnings, err := m.Refresh(); err != nil || len(warnings) != 0 {
				t.Fatalf("refresh after replacement: %v, warnings %v", err, warnings)
			}
			assertPaths(want...)
			events <- watcher.FileEvent{Path: path, Kind: watcher.Modified}
			if err := m.ReindexNow(nil); err != nil {
				t.Fatal(err)
			}
			assertPaths(want...)
			if change == "parent-is-file" {
				if err := m.ReindexNow([]string{path}); err != nil {
					t.Fatalf("reindex under a non-directory parent: %v", err)
				}
			}
		})
	}
}
