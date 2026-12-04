// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package gitindex_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/marcelocantos/sawmill/gitindex"
	"github.com/marcelocantos/sawmill/gitrepo"
)

// buildIndexRangeFixture creates an in-memory git repo with the given
// number of tiny commits (each writes a unique go file). Returns the
// indexer and the HEAD commit SHA.
func buildIndexRangeFixture(t *testing.T, commits int) (*gitindex.Indexer, string) {
	t.Helper()

	fs := memfs.New()
	storer := memory.NewStorage()
	r, err := git.Init(storer, fs)
	if err != nil {
		t.Fatalf("git init: %v", err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	sig := &object.Signature{Name: "T", Email: "t@example.com", When: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}

	var head string
	for i := 0; i < commits; i++ {
		path := fmt.Sprintf("f%d.go", i)
		content := fmt.Sprintf("package x\n\nvar V%d = %d\n", i, i)
		f, err := fs.Create(path)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatalf("write: %v", err)
		}
		f.Close()
		if _, err := wt.Add(path); err != nil {
			t.Fatalf("add: %v", err)
		}
		sig.When = sig.When.Add(time.Hour)
		h, err := wt.Commit(fmt.Sprintf("commit %d", i), &git.CommitOptions{Author: sig})
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		head = h.String()
	}

	repo := gitrepo.NewFromRepository(r)
	store, err := gitindex.OpenMemory()
	if err != nil {
		t.Fatalf("OpenMemory: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return gitindex.NewIndexer(store, repo), head
}

// TestIndexHead indexes a one-commit repository and verifies the commit is
// recorded. The repository is built in memory. Indexing the sawmill checkout
// parses every file in HEAD; under -race on a loaded machine that exceeded
// the package timeout, and a linked worktree used to fail earlier with
// "reading HEAD: reference not found".
func TestIndexHead(t *testing.T) {
	ix, headSHA := buildIndexRangeFixture(t, 1)

	if err := ix.IndexHead(); err != nil {
		t.Fatalf("IndexHead: %v", err)
	}

	indexed, err := ix.Store().IsCommitIndexed(headSHA)
	if err != nil {
		t.Fatalf("IsCommitIndexed: %v", err)
	}
	if !indexed {
		t.Fatal("expected HEAD commit to be marked indexed")
	}

	files, err := ix.Store().CommitFiles(headSHA)
	if err != nil {
		t.Fatalf("CommitFiles: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected at least one commit file for HEAD")
	}
}

// TestIndexHeadIdempotent verifies that indexing HEAD twice is a no-op.
func TestIndexHeadIdempotent(t *testing.T) {
	ix, _ := buildIndexRangeFixture(t, 1)

	if err := ix.IndexHead(); err != nil {
		t.Fatalf("IndexHead (first): %v", err)
	}
	if err := ix.IndexHead(); err != nil {
		t.Fatalf("IndexHead (second): %v", err)
	}
}

// TestIndexRange verifies that IndexRange stops after the requested limit.
// Uses an in-memory 5-commit fixture so the test is bounded and fast — the
// earlier incarnation walked the real sawmill repo and took minutes under
// -race in CI.
func TestIndexRange(t *testing.T) {
	ix, head := buildIndexRangeFixture(t, 5)

	const limit = 3
	n, err := ix.IndexRange(head, limit)
	if err != nil {
		t.Fatalf("IndexRange: %v", err)
	}
	if n != limit {
		t.Fatalf("expected %d indexed commits, got %d", limit, n)
	}
}

// TestIndexRangeIdempotent verifies that running IndexRange twice with the
// same limit succeeds (idempotent).
func TestIndexRangeIdempotent(t *testing.T) {
	ix, head := buildIndexRangeFixture(t, 4)

	const limit = 2
	if _, err := ix.IndexRange(head, limit); err != nil {
		t.Fatalf("IndexRange (first): %v", err)
	}
	if _, err := ix.IndexRange(head, limit); err != nil {
		t.Fatalf("IndexRange (second): %v", err)
	}
}
