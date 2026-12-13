// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/forest"
)

// fixtureCopy copies testdata/gofixture into a temp dir.
func fixtureCopy(t *testing.T) string {
	t.Helper()
	src, _ := filepath.Abs("testdata/gofixture")
	dir := filepath.Join(t.TempDir(), "gofixture")
	copyTree(t, src, dir)
	return dir
}

// 🎯T117.5: whichever verb produced it, a change that breaks a file's syntax
// never reaches disk.
func TestApplyRefusesSyntaxBreakingChange(t *testing.T) {
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	mustCall(t, h, "parse", map[string]any{"path": dir})
	file := filepath.Join(dir, "internal/backup/destination.go")
	orig, _ := os.ReadFile(file)
	broken := strings.Replace(string(orig), "func GCOldest(dir string, r Retention)", "func GCOldest(dir string, r Retention, dryRun: bool)", 1)
	h.mu.Lock()
	h.phase.pending = &PendingChanges{Changes: []forest.FileChange{{Path: file, Original: orig, NewSource: []byte(broken)}}}
	h.mu.Unlock()
	text, isErr, _ := h.Call("apply", map[string]any{"confirm": true})
	if !isErr || !strings.Contains(text, "internal/backup/destination.go:") || !strings.Contains(text, "Nothing was written") {
		t.Fatalf("apply should refuse naming file:line, got isErr=%v:\n%s", isErr, text)
	}
	if now, _ := os.ReadFile(file); string(now) != string(orig) {
		t.Fatal("apply wrote the broken change")
	}
}

// 🎯T117.6: parse on a file binds the project the file belongs to.
func TestParseFilePathBindsProject(t *testing.T) {
	dir := fixtureCopy(t)
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := closedAtEnd(t, NewHandler())
	out := mustCall(t, h, "parse", map[string]any{"path": filepath.Join(dir, "internal/store/store.go")})
	if !strings.Contains(out, "in "+dir+"\n") {
		t.Fatalf("parse of a file should bind %s:\n%s", dir, out)
	}
}

// 🎯T118: no parse, and no stale answers after an outside edit.
func TestNoParseAndFreshAfterExternalEdit(t *testing.T) {
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	// First call binds from root alone.
	out := mustCall(t, h, "query", map[string]any{"root": dir, "kind": "function", "name": "Exists"})
	if !strings.Contains(out, "Exists") {
		t.Fatalf("query with root should bind and answer:\n%s", out)
	}
	// An absolute path argument binds an unbound session too.
	h2 := closedAtEnd(t, NewHandler())
	out = mustCall(t, h2, "query", map[string]any{"path": filepath.Join(dir, "internal/backup"), "kind": "function", "name": "Exists"})
	if !strings.Contains(out, "Exists") {
		t.Fatalf("query with an absolute path should bind:\n%s", out)
	}

	// Edit outside sawmill and query in the same instant: the new function
	// must be visible, the deleted file gone.
	file := filepath.Join(dir, "internal/backup/probe.go")
	src, _ := os.ReadFile(file)
	if err := os.WriteFile(file, append(src, []byte("\nfunc FreshlyAdded() {}\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "internal/endpoint/endpoint.go")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out = mustCall(t, h, "query", map[string]any{"kind": "function", "name": "FreshlyAdded"})
	if !strings.Contains(out, "FreshlyAdded") {
		t.Fatalf("query right after an outside edit missed it (%s):\n%s", time.Since(start), out)
	}
	out = mustCall(t, h, "query", map[string]any{"kind": "function", "name": "SocketPath"})
	if strings.Contains(out, "SocketPath") {
		t.Fatalf("query answered from a deleted file:\n%s", out)
	}
}

// 🎯T117.2: an anchored rename at a use site renames the object, not just
// the token, and the module still builds.
func TestGoAnchoredRenameAtUseSite(t *testing.T) {
	requireGoTools(t)
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	main := filepath.Join(dir, "cmd/app/main.go")
	src, _ := os.ReadFile(main)
	line := 0
	for i, l := range strings.Split(string(src), "\n") {
		if strings.Contains(l, "fmt.Println(backup.DefaultDir(s.DBPath()))") {
			line = i + 1
		}
	}
	mustCall(t, h, "rename", map[string]any{"root": dir, "path": "cmd/app/main.go", "from": "DefaultDir", "to": "DirBeside", "line": line, "column": 1})
	applyPending(t, h)
	buildVet(t, dir)
	ep, _ := os.ReadFile(filepath.Join(dir, "internal/endpoint/endpoint.go"))
	if !strings.Contains(string(ep), "func DefaultDir()") {
		t.Error("anchored rename touched endpoint.DefaultDir")
	}
}

// 🎯T85: hover, definition and lsp_references return gopls's answers, and
// diagnostics is a real answer, not a timeout dressed as an empty one.
func TestLSPToolsAnswerOnGoFixture(t *testing.T) {
	requireGoTools(t)
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	file := filepath.Join(dir, "internal/backup/destination.go")
	pos := map[string]any{"root": dir, "file": file, "line": 14, "column": 6}
	if out := mustCall(t, h, "hover", pos); !strings.Contains(out, "func DefaultDir(dbPath string) string") {
		t.Errorf("hover:\n%s", out)
	}
	if out := mustCall(t, h, "definition", pos); !strings.Contains(out, "destination.go:14:6") {
		t.Errorf("definition:\n%s", out)
	}
	if out := mustCall(t, h, "lsp_references", pos); strings.Count(out, "\n") < 6 {
		t.Errorf("lsp_references should list the declaration and its 6 uses:\n%s", out)
	}
	if out := mustCall(t, h, "diagnostics", map[string]any{"file": file, "format": "json"}); strings.TrimSpace(out) != "[]" {
		t.Errorf("diagnostics on a clean file:\n%s", out)
	}
}

// 🎯T117.1: name-matched call edges see member and qualified calls in C++
// and C#, not only bare calls.
func TestCallEdgesSeeMemberCalls(t *testing.T) {
	h, _ := testHandlerWithDir(t, map[string]string{
		"proto.cpp": "struct Mode { int startMode(); };\nint Mode::startMode() { return 1; }\nint use(Mode* p, Mode m) { return p->startMode() + m.startMode(); }\nint q() { return Protocol::check(); }\n",
		"svc.cs":    "class PreviewService { public static void Show() {} }\nclass App { void Run() { PreviewService.Show(); } }\n",
	})
	for sym, want := range map[string]string{"startMode": "proto.cpp:3", "check": "proto.cpp:4", "Show": "svc.cs:2"} {
		out := mustCall(t, h, "find_references", map[string]any{"symbol": sym})
		if !strings.Contains(out, want) {
			t.Errorf("find_references %s: want %s\n%s", sym, want, out)
		}
	}
}
