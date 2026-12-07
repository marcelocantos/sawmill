// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

// TestClosedHandlerDropsPreview: Close drops the preview with the model, so
// apply on a closed handler reports nothing pending and writes nothing.
// Before 🎯T103, Close kept the preview and apply nil-dereferenced the model.
func TestClosedHandlerDropsPreview(t *testing.T) {
	const original = "def foo():\n    pass\n\nfoo()\n"
	h, dir := testHandlerWithDir(t, map[string]string{"main.py": original})

	text, isErr, err := h.handleRename(map[string]any{"from": "foo", "to": "bar"})
	if err != nil || isErr {
		t.Fatalf("rename: err=%v isErr=%v text=%s", err, isErr, text)
	}

	h.Close()

	text, isErr, err = h.handleApply(map[string]any{"confirm": true})
	if err != nil || isErr {
		t.Fatalf("apply after Close: err=%v isErr=%v text=%s", err, isErr, text)
	}
	if text != "No pending changes to apply." {
		t.Fatalf("apply after Close = %q, want no pending changes", text)
	}
	disk, err := os.ReadFile(filepath.Join(dir, "main.py"))
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != original {
		t.Fatalf("apply after Close wrote %q", disk)
	}
}
