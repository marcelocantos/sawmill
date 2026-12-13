//go:build darwin || linux

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/store"
)

func TestPruneStores(t *testing.T) {
	home := t.TempDir()
	old := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	defer func() { userHomeDir = old }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stale := time.Now().Add(-2 * retention)
	for _, root := range []string{"stale", "recent", "saved", "held", "unknown"} {
		dir := StoreDir(root)
		lease, err := HoldStore(dir)
		check(err)
		db, err := store.Open(StorePath(root))
		check(err)
		if root == "saved" {
			check(db.SaveConcept("example", "", []string{"example"}))
		}
		check(db.Close())
		if root == "held" {
			defer lease.Close()
		} else {
			check(lease.Close())
		}
		if root == "unknown" {
			check(os.WriteFile(dir+"/unexpected", nil, 0600))
		}
		if root != "recent" {
			check(os.Chtimes(StorePath(root), stale, stale))
			check(os.Chtimes(dir, stale, stale))
		}
	}
	check(PruneStores(true))
	_, err := os.Stat(StorePath("stale"))
	check(err)
	check(PruneStores(false))
	if _, err := os.Stat(StoreDir("stale")); !os.IsNotExist(err) {
		t.Fatalf("stale store remains: %v", err)
	}
	for _, root := range []string{"recent", "saved", "held", "unknown"} {
		_, err := os.Stat(StorePath(root))
		check(err)
	}
}

// Copy an open database after commit but before checkpoint. Closing the
// original must not drain the orphan WAL that contains the only summary.
func TestPruneOrphanWAL(t *testing.T) {
	home := t.TempDir()
	old := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	defer func() { userHomeDir = old }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stale := time.Now().Add(-2 * retention)
	for _, root := range []string{"derived", "paid"} {
		dir := StoreDir(root)
		check(os.MkdirAll(dir, 0700))
		src := filepath.Join(t.TempDir(), "store.db")
		db, err := store.Open(src)
		check(err)
		check(db.IndexFile("a.go", "go", time.Now(), "", nil, "owned", []store.SymbolRecord{{Name: "Example", FilePath: "a.go", Kind: "function"}}, nil))
		check(db.Close())
		db, err = store.Open(src)
		check(err)
		if root == "paid" {
			check(db.UpsertSummary(store.SummaryRecord{SymbolID: 1, Summary: "Keep", PromptID: "p", GeneratedAt: time.Now()}, nil))
		} else {
			check(db.UpsertFile("b.go", "go", time.Now(), "", nil, "owned"))
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			dst := StorePath(root) + suffix
			data, err := os.ReadFile(src + suffix)
			check(err)
			check(os.WriteFile(dst, data, 0600))
			check(os.Chtimes(dst, stale, stale))
		}
		check(db.Close())
		check(os.Chtimes(dir, stale, stale))
	}
	check(PruneStores(true))
	for _, root := range []string{"derived", "paid"} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			st, err := os.Stat(StorePath(root) + suffix)
			check(err)
			if !st.ModTime().Before(time.Now().Add(-retention)) {
				t.Fatal("preview modified " + st.Name())
			}
		}
	}
	check(PruneStores(false))
	if _, err := os.Stat(StoreDir("derived")); !os.IsNotExist(err) {
		t.Fatalf("orphan remains: %v", err)
	}
	db, err := store.Open(StorePath("paid"))
	check(err)
	defer db.Close()
	if row, ok := db.SummaryByID(1, "p"); !ok || row.Summary != "Keep" {
		t.Fatalf("paid summary lost: %v", row)
	}
}

func TestPruneMissingTempRoots(t *testing.T) {
	home := t.TempDir()
	old := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	defer func() { userHomeDir = old }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"missing", "empty", "present", "saved", "mismatch", "held"} {
		root := t.TempDir()
		dir := StoreDir(root)
		lease, err := HoldStore(dir)
		check(err)
		db, err := store.Open(StorePath(root))
		check(err)
		switch kind {
		case "empty":
			check(db.RecordRoot(root))
		case "mismatch":
			check(db.UpsertFile(filepath.Join(root+"-other", "file.go"), "go", time.Now(), "", nil, "owned"))
		default:
			check(db.UpsertFile(filepath.Join(root, "sub", "file.go"), "go", time.Now(), "", nil, "owned"))
		}
		if kind == "saved" {
			check(db.SaveConcept("example", "", nil))
		}
		check(db.Close())
		if kind == "held" {
			defer lease.Close()
		} else {
			check(lease.Close())
		}
		if kind != "present" {
			check(os.Remove(root))
		}
		check(PruneStores(true))
		_, err = os.Stat(StorePath(root))
		check(err)
		check(PruneStores(false))
		_, err = os.Stat(dir)
		if kind == "missing" || kind == "empty" {
			if !os.IsNotExist(err) {
				t.Fatalf("%s still present: %v", kind, err)
			}
		} else {
			check(err)
		}
	}
}
