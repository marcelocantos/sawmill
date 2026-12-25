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
