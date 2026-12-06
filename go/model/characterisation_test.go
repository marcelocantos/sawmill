// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model_test

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/marcelocantos/sawmill/model"
)

// indexHeadWriters pins the fifo write ends that keep IndexHead blocked in
// ReadBlob. Dropping the *os.File lets the finalizer close it, which wakes
// IndexHead onto a store Close has already closed.
var indexHeadWriters []*os.File

// insideDebounce is well under the watcher's 100ms window (watcher.go
// debounceDuration). The remove has to be processed before that window
// flushes. A wider gap loses the race when -race stalls the watcher loop,
// and the lone Removed then drops the row.
const insideDebounce = 10 * time.Millisecond

// TestCharacterisationManagerStaleRow records the index after a Modified event
// that swallowed a delete inside one debounce window. Today's flush is
// Modified, parseAndIndexFile returns on the ReadFile error, and the row stays.
// A lone delete is the other cell: the path is gone.
func TestCharacterisationManagerStaleRow(t *testing.T) {
	const original = "package main\n\ntype Widget struct{ w int }\n"

	t.Run("Modified then Removed", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "widget.go")
		if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		m := loadModel(t, dir)

		if err := appendLine(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(insideDebounce)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(debounceSettle)

		src, listed := storeSource(t, m, path)
		if !listed {
			t.Fatal("FileAccessors after Modified then Removed: path absent, want it listed")
		}
		if src != original {
			t.Fatalf("indexed source = %q, want %q", src, original)
		}
	})

	t.Run("lone Removed", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "gone.go")
		if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		m := loadModel(t, dir)

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(debounceSettle)

		if _, listed := storeSource(t, m, path); listed {
			t.Fatal("FileAccessors after a lone delete: path listed, want it absent")
		}
	})
}

// TestCharacterisationCloseDuringIndexHead records one Close while IndexHead
// is blocked reading the HEAD blob. Today's Close returns without joining that
// goroutine.
//
// A second Close is not called. model.Close closes the done channel
// unconditionally, so the second call panics. That cell waits for the
// idempotent-close candidate.
func TestCharacterisationCloseDuringIndexHead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("IndexHead is held on a fifo standing in for the HEAD blob")
	}

	dir := t.TempDir()
	const body = "package main\n\ntype Held struct{}\n"
	path := filepath.Join(dir, "held.go")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("git init: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("held.go"); err != nil {
		t.Fatalf("add: %v", err)
	}
	sig := &object.Signature{
		Name:  "Test",
		Email: "test@example.com",
		When:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	hash, err := wt.Commit("add held", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	commit, err := repo.CommitObject(hash)
	if err != nil {
		t.Fatalf("commit object: %v", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	file, err := tree.File("held.go")
	if err != nil {
		t.Fatalf("blob: %v", err)
	}
	blob := file.Hash.String()
	obj := filepath.Join(dir, ".git", "objects", blob[:2], blob[2:])
	if _, err := os.Stat(obj); err != nil {
		t.Fatalf("loose object %s: %v", obj, err)
	}
	if err := os.Remove(obj); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(obj, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	m, err := model.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Wait until IndexHead is inside ReadBlob. A non-blocking open for write
	// succeeds only while a reader has the fifo open. Hold the writer and
	// write nothing, so that read stays blocked through Close. Closing the
	// writer would wake IndexHead onto the store Close is about to close.
	var writer *os.File
	deadline := time.Now().Add(3 * time.Second)
	for {
		f, openErr := os.OpenFile(obj, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if openErr == nil {
			writer = f
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("IndexHead never opened the HEAD blob: %v", openErr)
		}
		time.Sleep(time.Millisecond)
	}
	// Leave writer open. Closing it unblocks ReadBlob, and IndexHead then uses
	// the store Close has shut. The goroutine stays blocked until the process
	// exits. A second Close is still not called.
	indexHeadWriters = append(indexHeadWriters, writer)

	done := make(chan error, 1)
	go func() { done <- m.Close() }()

	got := "blocked"
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
		got = "returned"
	case <-time.After(3 * time.Second):
	}
	const want = "returned"
	if got != want {
		t.Fatalf("Close while IndexHead is in flight: %s, want %s", got, want)
	}
}

func loadModel(t *testing.T, dir string) *model.CodebaseModel {
	t.Helper()
	m, err := model.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func appendLine(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString("// x\n")
	cerr := f.Close()
	if err != nil {
		return err
	}
	return cerr
}

func storeSource(t *testing.T, m *model.CodebaseModel, path string) (string, bool) {
	t.Helper()
	accessors, err := m.FileAccessors("")
	if err != nil {
		t.Fatalf("FileAccessors: %v", err)
	}
	for _, acc := range accessors {
		if acc.Path() != path {
			continue
		}
		b, err := acc.Source()
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		return string(b), true
	}
	return "", false
}
