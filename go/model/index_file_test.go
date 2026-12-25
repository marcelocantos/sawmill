// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/scope"
	"github.com/marcelocantos/sawmill/store"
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
	classifier, err := scope.New(corpus)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if _, err := incrementalParse(corpus, s, classifier); !errors.Is(err, crash) {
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

	if _, err := incrementalParse(corpus, s, classifier); err != nil {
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

	if _, err := incrementalParse(corpus, s, classifier); err != nil {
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
	classifier, err := scope.New(corpus)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if _, err := incrementalParse(corpus, s, classifier); err != nil {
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
	if _, err := incrementalParse(corpus, s, classifier); !errors.Is(err, crash) {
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

	if _, err := incrementalParse(corpus, s, classifier); err != nil {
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
