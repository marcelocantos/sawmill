// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package modelpool

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCharacterisationPool records Get, Release to idle, Get again before the
// idle timeout, and CloseAll. The literals are today's refcount and timer.
func TestCharacterisationPool(t *testing.T) {
	root := tempRoot(t)
	p := New()

	first, err := p.Get(root)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got, want := p.entries[root].refs, 1; got != want {
		t.Fatalf("refs after Get = %d, want %d", got, want)
	}
	if p.entries[root].timer != nil {
		t.Fatal("timer after Get is set, want nil")
	}

	p.Release(root)
	if got, want := p.entries[root].refs, 0; got != want {
		t.Fatalf("refs after Release to idle = %d, want %d", got, want)
	}
	if p.entries[root].timer == nil {
		t.Fatal("timer after Release to idle is nil, want one timer")
	}

	again, err := p.Get(root)
	if err != nil {
		t.Fatalf("Get before timeout: %v", err)
	}
	if again != first {
		t.Fatal("Get before the idle timeout returned a different model, want the same one")
	}
	if got, want := p.entries[root].refs, 1; got != want {
		t.Fatalf("refs after Get before timeout = %d, want %d", got, want)
	}
	if p.entries[root].timer != nil {
		t.Fatal("timer after Get before timeout is set, want nil")
	}

	p.CloseAll()
	if p.entries != nil {
		t.Fatal("entries after CloseAll is non-nil, want nil")
	}
	if _, err := first.Store.FileCount(); err == nil {
		t.Fatal("FileCount after CloseAll succeeded, want an error from the closed store")
	}
}

// TestCharacterisationPoolExtraRelease records a second Release on an idle
// entry. It is a no-op: refs stay 0 and the idle timer stays the one already
// armed. 🎯T104 changed this cell from refs -1 and a second timer.
func TestCharacterisationPoolExtraRelease(t *testing.T) {
	root := tempRoot(t)
	p := New()

	m, err := p.Get(root)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	p.Release(root)
	idle := p.entries[root].timer
	if idle == nil {
		t.Fatal("timer after Release to idle is nil, want one timer")
	}

	p.Release(root)
	if got, want := p.entries[root].refs, 0; got != want {
		t.Errorf("refs after a second Release on an idle entry = %d, want %d", got, want)
	}
	if p.entries[root].timer != idle {
		t.Errorf("second Release armed another timer, want the idle timer unchanged")
	}
	// Stop every timer this cell armed so a later eviction cannot close the
	// model out from under the explicit Close below.
	if timer := p.entries[root].timer; timer != nil && !timer.Stop() {
		t.Errorf("the idle timer was already stopped, want it still armed")
	}
	if p.entries[root].timer != idle {
		idle.Stop()
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func tempRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
