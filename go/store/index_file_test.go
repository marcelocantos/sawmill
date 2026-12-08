// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func TestIndexFileOneCommit(t *testing.T) {
	s := openTestStore(t)
	s.db.SetMaxOpenConns(1)
	var commits atomic.Int32
	ctx := context.Background()
	c, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = c.Raw(func(dc any) error {
		hooker, ok := dc.(sqlite.HookRegisterer)
		if !ok {
			t.Fatalf("%T is not a commit-hook registerer", dc)
		}
		hooker.RegisterCommitHook(func() int32 {
			commits.Add(1)
			return 0
		})
		return nil
	})
	c.Close()
	if err != nil {
		t.Fatal(err)
	}

	mtime := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	symbols := []SymbolRecord{{
		Name: "F", Kind: "function", FilePath: "a.go",
		StartByte: 0, EndByte: 20, Signature: "func F()", Doc: "F is a function",
	}}
	edges := []EdgeRecord{{Kind: "call", DstName: "F", StartByte: 1, EndByte: 2, StartLine: 1, StartCol: 1}}
	if err := s.IndexFile("a.go", "go", mtime, "h", []byte("package p\nfunc F() {}\n"), "owned", symbols, edges); err != nil {
		t.Fatal(err)
	}
	if got := commits.Load(); got != 1 {
		t.Fatalf("commits = %d, want 1", got)
	}

	gotSyms, err := s.SymbolsInFile("a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSyms) != 1 || gotSyms[0].Name != "F" {
		t.Fatalf("symbols = %+v", gotSyms)
	}
	hits, err := s.SearchCode("function", "", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Name != "F" {
		t.Fatalf("fts hits = %+v", hits)
	}
	refs, err := s.ExpandReverse("F", "", "call")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("refs = %+v", refs)
	}

	before := commits.Load()
	if err := s.UpsertFile("a.go", "go", mtime, "h2", nil, "owned"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSymbols("a.go", symbols); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRefs("a.go", edges); err != nil {
		t.Fatal(err)
	}
	if got := commits.Load() - before; got != 3 {
		t.Fatalf("separate writes committed %d times, want 3", got)
	}
}

func TestIndexFileAbortRollsBack(t *testing.T) {
	s := openTestStore(t)
	s.TestingAbortAfterFile(func() error { return errors.New("crash") })
	err := s.IndexFile("a.go", "go", time.Now(), "h", []byte("package p"), "owned",
		[]SymbolRecord{{Name: "F", Kind: "function", FilePath: "a.go", StartByte: 0, EndByte: 10}},
		[]EdgeRecord{{Kind: "call", DstName: "F", StartByte: 1, EndByte: 2}},
	)
	if err == nil || err.Error() != "crash" {
		t.Fatalf("IndexFile err = %v, want crash", err)
	}
	n, err := s.FileCount()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("files = %d after crash, want 0", n)
	}
	syms, err := s.SymbolsInFile("a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(syms) != 0 {
		t.Fatalf("symbols = %+v after crash", syms)
	}
	refs, err := s.ExpandReverse("F", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 {
		t.Fatalf("refs = %+v after crash", refs)
	}
}
