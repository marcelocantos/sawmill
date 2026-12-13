// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/store"
	"github.com/marcelocantos/sawmill/watcher"
)

func TestEventWriteBudget(t *testing.T) {
	small := eventBytes(t, 4000)
	large := eventBytes(t, 40000)
	if large*2 >= small*3 {
		t.Fatalf("10x graph grew WAL from %d to %d bytes (limit <1.5x)", small, large)
	}
}

func eventBytes(t *testing.T, n int) int64 {
	t.Helper()
	root := t.TempDir()
	dbPath := filepath.Join(root, "store.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A cycle keeps every background symbol connected. Seed directly so
	// the test measures one real watcher edit, not bulk parser performance.
	if err := s.UpsertFile("other.go", "go", time.Now(), "", nil, "owned"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<?)
 INSERT INTO symbols(id,name,kind,file_path,start_line,start_col,end_line,end_col,start_byte,end_byte)
 SELECT i,'Other'||i,'function','other.go',0,0,0,0,0,0 FROM seq`, n)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO symbol_refs(src_symbol_id,src_file_path,dst_name,kind,start_byte,end_byte,start_line,start_col)
 SELECT id,file_path,'Other'||(id%?+1),'call',0,0,0,0 FROM symbols`, n)
	if err != nil {
		t.Fatal(err)
	}
	m := CodebaseModel{Store: s}
	p := filepath.Join(root, "edit.go")
	edit := func(name string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("package example\nfunc "+name+"(){}\nfunc Caller(){"+name+"()}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		m.applyEvent(watcher.FileEvent{Kind: watcher.Modified, Path: p})
		// Include the full refresh, even if the debounce has not fired yet.
		if err := s.RecomputeImportance(); err != nil {
			t.Fatal(err)
		}
		got, err := s.CentralSymbols("*edit.go", "function", 1)
		if err != nil || len(got) != 1 || got[0].Name != name {
			t.Fatalf("want %s ranked first, got %v (%v)", name, got, err)
		}
	}
	edit("Before")
	var busy, frames, done int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil || busy != 0 {
		t.Fatalf("checkpoint: %v busy=%d", err, busy)
	}
	edit("After")
	wal, err := os.Stat(dbPath + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	const maxBytes = 256 << 10
	t.Logf("%d connected symbols, edit and rank refresh wrote %d WAL bytes", n, wal.Size())
	if wal.Size() == 0 || wal.Size() > maxBytes {
		t.Fatalf("WAL bytes %d outside (0,%d]", wal.Size(), maxBytes)
	}
	return wal.Size()
}
