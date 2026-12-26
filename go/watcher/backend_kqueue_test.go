// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package watcher

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/scope"
)

func TestWatchMeasurementFailureFailsClosed(t *testing.T) {
	root := t.TempDir()
	classifier, err := scope.New(root)
	if err != nil {
		t.Fatal(err)
	}
	w := &Watcher{root: root, classifier: classifier, done: make(chan struct{}), stopped: make(chan struct{})}
	broken := errors.New("cannot read descriptor table")
	backend, err := startKqueue(w, func() (int, error) { return 0, broken })
	if backend != nil || !errors.Is(err, broken) {
		t.Fatalf("startup measurement failure opened a watcher: %v", err)
	}

	measured := false
	w.backend, err = startKqueue(w, func() (int, error) {
		if measured {
			return 0, broken
		}
		measured = true
		return 10, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan FileEvent)
	go w.run(events)
	defer w.Close()
	if err := os.WriteFile(filepath.Join(root, "new.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-events:
		if ok || !errors.Is(w.Failure(), broken) {
			t.Fatalf("growth measurement failure did not stop watching: %v", w.Failure())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher didn't stop after losing its measurement")
	}
}

func TestWatchSkipsUnreadableNonSource(t *testing.T) {
	root := t.TempDir()
	unreadable := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(unreadable, []byte("private notes"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(unreadable); !os.IsPermission(err) {
		t.Skipf("process can read a mode-000 file: %v", err)
	}

	w, events, err := Watch(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	source := filepath.Join(root, "new.go")
	if err := os.WriteFile(source, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case ev, ok := <-events:
		if !ok || ev.Path != source {
			t.Fatalf("watch event = %v (%t), want %s; watch failure: %v", ev, ok, source, w.Failure())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher missed the new source")
	}
}
