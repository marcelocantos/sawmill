// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestCharacterisationSessionShapes records the five live Handler shapes as
// nil or set for pending and lastBackups. The pairs are literals from
// docs/lenses/state-machines.md.
func TestCharacterisationSessionShapes(t *testing.T) {
	h, _ := testHandlerWithDir(t, map[string]string{
		"main.py": "def foo():\n    pass\n\nfoo()\n",
	})
	t.Cleanup(h.Close)

	// 1. Bound, no preview, no undo.
	assertShape(t, "after parse", h, false, false)

	text, isErr, err := h.handleRename(map[string]any{"from": "foo", "to": "bar"})
	if err != nil || isErr {
		t.Fatalf("rename: err=%v isErr=%v text=%s", err, isErr, text)
	}
	// 2. Preview, no undo.
	assertShape(t, "after preview", h, true, false)

	text, isErr, err = h.handleApply(map[string]any{"confirm": true})
	if err != nil || isErr {
		t.Fatalf("apply: err=%v isErr=%v text=%s", err, isErr, text)
	}
	// 3. Applied.
	assertShape(t, "after apply", h, false, true)

	text, isErr, err = h.handleRename(map[string]any{"from": "bar", "to": "baz"})
	if err != nil || isErr {
		t.Fatalf("rename again: err=%v isErr=%v text=%s", err, isErr, text)
	}
	// 4. Preview while the undo manifest is still there.
	assertShape(t, "after preview again", h, true, true)

	// Shape 5 is a failed rename after content was written. It needs its own
	// session; continuing this one would apply the second preview.
}

// TestCharacterisationPartialRenameShape is shape 5: content was written, the
// rename failed, and both pending and lastBackups are set.
func TestCharacterisationPartialRenameShape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	h, dir := testHandlerWithDir(t, map[string]string{
		"utils.py": "def helper():\n    pass\n",
		"main.py":  "import utils\n\nutils.helper()\n",
	})
	t.Cleanup(h.Close)

	ro := filepath.Join(dir, "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })

	text, isErr, err := h.handleRenameFile(map[string]any{
		"from": "utils.py",
		"to":   "ro/utils.py",
	})
	if err != nil || isErr {
		t.Fatalf("rename_file: err=%v isErr=%v text=%s", err, isErr, text)
	}

	text, isErr, err = h.handleApply(map[string]any{"confirm": true})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !isErr {
		t.Fatalf("apply succeeded, want the rename to fail: %s", text)
	}
	// 5. Partial apply. Same pointer shape as preview-while-undo, reached
	// through the rename failure.
	assertShape(t, "after partial rename", h, true, true)
}

// TestCharacterisationUndoIndex records the store immediately after undo,
// with no sleep for the watcher. The bytes on disk are the restored original.
// The index still holds the applied text.
func TestCharacterisationUndoIndex(t *testing.T) {
	const original = "def foo():\n    pass\n\nfoo()\n"
	const applied = "def bar():\n    pass\n\nbar()\n"

	h, dir := testHandlerWithDir(t, map[string]string{"main.py": original})
	t.Cleanup(h.Close)
	path := filepath.Join(dir, "main.py")

	text, isErr, err := h.handleRename(map[string]any{"from": "foo", "to": "bar"})
	if err != nil || isErr {
		t.Fatalf("rename: err=%v isErr=%v text=%s", err, isErr, text)
	}
	text, isErr, err = h.handleApply(map[string]any{"confirm": true})
	if err != nil || isErr {
		t.Fatalf("apply: err=%v isErr=%v text=%s", err, isErr, text)
	}
	text, isErr, err = h.handleUndo(nil)
	if err != nil || isErr {
		t.Fatalf("undo: err=%v isErr=%v text=%s", err, isErr, text)
	}

	disk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != original {
		t.Fatalf("disk after undo = %q, want %q", disk, original)
	}
	if got := indexedSource(t, h, path); got != applied {
		t.Fatalf("index after undo, before any sleep = %q, want %q", got, applied)
	}
}

// assertShape compares pending and lastBackups against literals.
// wantPending and wantBackups are true when the pointer is non-nil.
func assertShape(t *testing.T, when string, h *Handler, wantPending, wantBackups bool) {
	t.Helper()
	if got := h.phase.pending != nil; got != wantPending {
		t.Fatalf("%s: pending set = %v, want %v", when, got, wantPending)
	}
	if got := h.phase.lastBackups != nil; got != wantBackups {
		t.Fatalf("%s: lastBackups set = %v, want %v", when, got, wantBackups)
	}
}

func indexedSource(t *testing.T, h *Handler, path string) string {
	t.Helper()
	accessors, err := h.phase.model.FileAccessors("")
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
		return string(b)
	}
	t.Fatalf("index has no row for %s", path)
	return ""
}
