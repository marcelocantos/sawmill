// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/store"
	"github.com/marcelocantos/sawmill/watcher"
)

func TestEventWriteBudget(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "store.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := CodebaseModel{Store: s}
	const unrelated = 4000
	syms := make([]store.SymbolRecord, unrelated)
	for i := range syms {
		syms[i] = store.SymbolRecord{Name: fmt.Sprintf("Other%d", i), Kind: "function", FilePath: "other.go"}
	}
	if err := s.IndexFile("other.go", "go", time.Now(), "", nil, "owned", syms, nil); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "edit.go")
	edit := func(name string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("package example\nfunc "+name+"(){}\nfunc Caller(){"+name+"()}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		m.applyEvent(watcher.FileEvent{Kind: watcher.Modified, Path: p})
		got, err := s.CentralSymbols("", "function", 1)
		if err != nil || len(got) != 1 || got[0].Name != name {
			t.Fatalf("want %s ranked first, got %v (%v)", name, got, err)
		}
	}
	edit("Before")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var busy, frames, done int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil || busy != 0 {
		t.Fatalf("checkpoint: %v busy=%d", err, busy)
	}
	edit("After")
	wal, err := os.Stat(dbPath + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	// The WAL starts empty. Include the first ranked read so deferring a
	// global rewrite until a query cannot pass. Stay below auto-checkpoint.
	const maxBytes = 256 << 10
	t.Logf("one edit and ranked read wrote %d WAL bytes", wal.Size())
	if wal.Size() == 0 || wal.Size() > maxBytes {
		t.Fatalf("WAL bytes %d outside (0,%d]", wal.Size(), maxBytes)
	}
}
