// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRecomputeImportanceRanksCentralFunction(t *testing.T) {
	s := openTestStore(t)

	// Three functions in one file: Helper is called by both other functions.
	// PageRank should rank Helper highest.
	seedFile(t, s, "a.go",
		[]SymbolRecord{
			{Name: "Outer", Kind: "function", FilePath: "a.go", StartByte: 0, EndByte: 100},
			{Name: "Inner", Kind: "function", FilePath: "a.go", StartByte: 150, EndByte: 200},
			{Name: "Helper", Kind: "function", FilePath: "a.go", StartByte: 300, EndByte: 400},
		},
		[]EdgeRecord{
			{Kind: "call", DstName: "Helper", StartByte: 50, EndByte: 56},
			{Kind: "call", DstName: "Helper", StartByte: 170, EndByte: 176},
		},
	)

	if err := s.RecomputeImportance(); err != nil {
		t.Fatal(err)
	}

	results, err := s.CentralSymbols("", "function", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected at least one ranked symbol")
	}
	// Helper should be ranked first.
	if results[0].Name != "Helper" {
		t.Errorf("top central symbol = %q, want Helper", results[0].Name)
	}
	// Importance is normalised — should be > base rate (1/N).
	if results[0].Importance <= 1.0/3.0 {
		t.Errorf("Helper importance %.4f should exceed base 1/N=%.4f", results[0].Importance, 1.0/3.0)
	}
}

func TestCentralSymbolsPathFilter(t *testing.T) {
	s := openTestStore(t)
	seedFile(t, s, "a.go",
		[]SymbolRecord{
			{Name: "F", Kind: "function", FilePath: "a.go", StartByte: 0, EndByte: 100},
			{Name: "G", Kind: "function", FilePath: "a.go", StartByte: 150, EndByte: 200},
		},
		[]EdgeRecord{{Kind: "call", DstName: "G", StartByte: 5, EndByte: 10}},
	)
	seedFile(t, s, "b/x.go",
		[]SymbolRecord{
			{Name: "X", Kind: "function", FilePath: "b/x.go", StartByte: 0, EndByte: 100},
			{Name: "Y", Kind: "function", FilePath: "b/x.go", StartByte: 150, EndByte: 200},
		},
		[]EdgeRecord{{Kind: "call", DstName: "Y", StartByte: 5, EndByte: 10}},
	)
	if err := s.RecomputeImportance(); err != nil {
		t.Fatal(err)
	}
	res, err := s.CentralSymbols("b/*", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.FilePath != "b/x.go" {
			t.Errorf("path glob 'b/*' returned %s", r.FilePath)
		}
	}
}

func TestRecomputeImportanceEmptyStore(t *testing.T) {
	s := openTestStore(t)
	if err := s.RecomputeImportance(); err != nil {
		t.Errorf("RecomputeImportance on empty store: %v", err)
	}
}

// Exercise the real read transaction on disk. Wait for the background
// graph scan to borrow a connection before timing an unrelated lookup.
func TestQueriesDuringRankRefresh(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedFile(t, s, "a.go", []SymbolRecord{{Name: "Needle", Kind: "function", FilePath: "a.go", EndByte: 10}}, nil)
	if err := s.RecomputeImportance(); err != nil {
		t.Fatal(err)
	}
	const count = 40000
	_, err = s.db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<?)
 INSERT INTO symbols(name,kind,file_path,start_line,start_col,end_line,end_col,start_byte,end_byte)
 SELECT 'Other'||i,'function','a.go',0,0,0,0,0,0 FROM seq`, count)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO symbol_refs(src_symbol_id,src_file_path,dst_name,kind,start_byte,end_byte,start_line,start_col)
 SELECT id,file_path,'Needle','call',0,0,0,0 FROM symbols`)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	s.graphChanged()
	deadline := started.Add(rankQuiet + 5*time.Second)
	for s.db.Stats().InUse == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no background rank scan")
		}
		time.Sleep(time.Millisecond)
	}
	lookup := time.Now()
	got, err := s.FindSymbols("Needle", "function")
	if err != nil || len(got) != 1 {
		t.Fatalf("lookup: %v %v", got, err)
	}
	elapsed := time.Since(lookup)
	search := time.Now()
	hits, err := s.SearchCode("Needle", "", "", 1)
	if err != nil || len(hits) != 1 || hits[0].Name != "Needle" {
		t.Fatalf("search: %v %v", hits, err)
	}
	duration := time.Since(search)
	indexStart := time.Now()
	if err := s.IndexFile("edit.go", "go", time.Now(), "", nil, "owned", nil, nil); err != nil {
		t.Fatal(err)
	}
	indexElapsed := time.Since(indexStart)
	t.Logf("IndexFile %s", indexElapsed)
	if s.ranks.compute.TryLock() {
		s.ranks.compute.Unlock()
		t.Fatal("queries did not finish during refresh")
	}
	s.ranks.compute.Lock()
	s.ranks.compute.Unlock()
	t.Logf("FindSymbols %s, SearchCode %s, refresh remaining from lookup start %s", elapsed, duration, time.Since(lookup))
	const budget = 250 * time.Millisecond
	if elapsed > budget || duration > budget || indexElapsed > budget {
		t.Fatal("query stalled behind PageRank")
	}
	if scores := s.ranks.current.Load(); scores == nil || len(*scores) != count+1 {
		t.Fatal("refresh failed to publish")
	}
}

func TestRankFailureAndConnectionReplacement(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedFile(t, s, "a.go", []SymbolRecord{{Name: "Needle", Kind: "function", FilePath: "a.go", EndByte: 10}}, nil)
	if err := s.RecomputeImportance(); err != nil {
		t.Fatal(err)
	}
	s.db.SetMaxIdleConns(0)
	var fk int
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign keys %d: %v", fk, err)
	}
	if _, err := s.db.Exec("DROP TABLE symbol_refs"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecomputeImportance(); err == nil {
		t.Fatal("expected refresh failure")
	}
	hits, err := s.SearchCode("Needle", "", "", 1)
	if err != nil || len(hits) != 1 || hits[0].Score > -0.5 {
		t.Fatalf("lost previous rank: %v %v", hits, err)
	}
}

// No quiet window occurs before the deadline. A debounce without a cap
// would still have no published snapshot at the end of the edit stream.
func TestContinuousEditsPublishRanks(t *testing.T) {
	s := openTestStore(t)
	const interval = time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	start := time.Now()
	for i := 0; i <= 32; i++ {
		if i > 0 {
			<-ticker.C
		}
		if err := s.IndexFile("a.go", "go", time.Now(), "", nil, "owned", []SymbolRecord{{Name: "Edited", FilePath: "a.go", Kind: "function"}}, nil); err != nil {
			t.Fatal(err)
		}
		if i < 29 && s.ranks.current.Load() != nil {
			t.Fatal("unexpected quiet window during continuous edits")
		}
	}
	if ranks := s.ranks.current.Load(); ranks == nil || len(*ranks) != 1 {
		t.Fatalf("no snapshot during %s of continuous edits", time.Since(start))
	}
}
