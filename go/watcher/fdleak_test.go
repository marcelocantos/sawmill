// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package watcher_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/fdusage"
	"github.com/marcelocantos/sawmill/watcher"
)

// Closing a watcher returns every descriptor it opened. The daemon opens a
// watcher each time a project model loads and closes it on eviction, so any
// residue accumulates until the machine's file table is full: fsnotify 1.9.0
// kept all of them, and the daemon reached 245,756 open files.
func TestCloseReturnsEveryDescriptor(t *testing.T) {
	root := buildTree(t, 40, 0)
	sub := filepath.Join(root, "sub", "deeper")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	classifier := newTestClassifier(t, root)
	cycle := func() {
		w, events, err := watcher.Watch(root, classifier)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		for range events {
		}
	}
	count := func() int {
		n, err := fdusage.Count()
		if err != nil {
			t.Skipf("descriptor counting unavailable: %v", err)
		}
		return n
	}

	cycle() // the runtime opens its own poller descriptors on first use
	before := count()
	for range 10 {
		cycle()
	}
	// The kqueue and its pipe are closed by the reader goroutine just after
	// Close returns, hence the wait and the small slack.
	settled(t, func() bool { return count() <= before+4 }, func() {
		t.Errorf("descriptors after 10 watch/close cycles = %d, was %d", count(), before)
	})
}

func settled(t *testing.T, ok func() bool, fail func()) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			fail()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
