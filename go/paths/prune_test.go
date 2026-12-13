//go:build darwin || linux

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import (
	"os"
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
