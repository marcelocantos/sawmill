// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAddFileLandsUnderRoot is the regression for ENT-001: a codegen
// ctx.addFile() with a relative path must land under the bound project root,
// not under whatever directory the server process happens to be running in.
// The path stored on FileChange is the path os.Rename targets, so a bare
// relative path writes into the process CWD — for a daemon-launched server,
// somewhere entirely outside the project.
func TestAddFileLandsUnderRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte("pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The process CWD is where an unconfined relative path would land. Nothing
	// may appear there.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	strayPath := filepath.Join(cwd, "ent001_stray.py")
	if _, err := os.Stat(strayPath); err == nil {
		t.Fatalf("test precondition: %s already exists", strayPath)
	}
	t.Cleanup(func() { _ = os.Remove(strayPath) })

	h := parseHandlerRooted(t, root)
	text, isErr, err := h.handleCodegen(map[string]any{
		"program": `ctx.addFile("ent001_stray.py", "# generated\n");`,
	})
	if err != nil {
		t.Fatalf("handleCodegen: %v", err)
	}
	if isErr {
		t.Fatalf("handleCodegen returned error: %s", text)
	}

	text, isErr, err = h.handleApply(map[string]any{"confirm": true})
	if err != nil {
		t.Fatalf("handleApply: %v", err)
	}
	if isErr {
		t.Fatalf("handleApply returned error: %s", text)
	}

	if _, err := os.Stat(filepath.Join(root, "ent001_stray.py")); err != nil {
		t.Errorf("generated file did not land under the project root: %v", err)
	}
	if _, err := os.Stat(strayPath); err == nil {
		t.Errorf("generated file landed in the process CWD at %s", strayPath)
	}
}

// TestAddFileRejectsEscape is the second half of ENT-001: a codegen
// ctx.addFile() whose path traverses out of the project root must be refused.
// New files carry a nil Original, so ApplyWithBackup records no backup for
// them — an escaped write overwrites an arbitrary external file
// irrecoverably, and a subsequent undo would delete it outright.
func TestAddFileRejectsEscape(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte("pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const victimContent = "IMPORTANT ORIGINAL CONTENT"
	victim := filepath.Join(base, "victim.py")
	if err := os.WriteFile(victim, []byte(victimContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unconfined, "../victim.py" resolves against the process CWD instead, so
	// clean up that stray too rather than leaving one in the source tree when
	// this test is red.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(filepath.Dir(cwd), "victim.py")) })

	h := parseHandlerRooted(t, root)
	text, isErr, err := h.handleCodegen(map[string]any{
		"program": `ctx.addFile("../victim.py", "pwned");`,
	})
	if err != nil {
		t.Fatalf("handleCodegen: %v", err)
	}
	if !isErr {
		// Not fatal: the apply below is the destructive half, and it must be
		// checked whether or not codegen itself rejected the path.
		t.Errorf("expected escaping addFile path to be rejected, got: %s", text)
	}

	if _, _, err := h.handleApply(map[string]any{"confirm": true}); err != nil {
		t.Fatalf("handleApply: %v", err)
	}

	if b, _ := os.ReadFile(victim); string(b) != victimContent {
		t.Fatalf("external victim file was clobbered: %q", b)
	}
}
