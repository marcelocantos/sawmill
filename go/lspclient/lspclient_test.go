// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lspclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/adapters"
)

// TestPoolNilCommand verifies that Pool.Get returns nil when the adapter's
// LSPCommand() returns nil.
func TestPoolNilCommand(t *testing.T) {
	pool := NewPool()
	defer pool.Close()

	// baseAdapter returns nil for LSPCommand.
	adapter := &adapters.CppAdapter{}
	// CppAdapter returns ["clangd"], so use a custom nil-command test.
	// Instead, test with a mock that returns nil.
	_ = adapter

	// Directly test: an adapter with a non-existent binary should return nil.
	// We rely on the binary not being at a fake path.
	pool2 := NewPool()
	defer pool2.Close()

	c := pool2.Get(&nilLSPAdapter{}, "/tmp")
	if c != nil {
		c.Close()
		t.Fatal("expected nil client for adapter with nil LSPCommand")
	}
}

// TestPoolNonExistentBinary verifies that Pool.Get returns nil when the LSP
// binary does not exist on PATH.
func TestPoolNonExistentBinary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GOBIN", "")
	t.Setenv("GOPATH", home)
	pool := NewPool()
	defer pool.Close()

	c := pool.Get(&fakeLSPAdapter{cmd: []string{"nonexistent-lsp-binary-xyz"}}, home)
	if c != nil {
		c.Close()
		t.Fatal("expected nil client for non-existent binary")
	}
}

// TestParseLSPLocationsNull verifies that null JSON returns nil locations.
func TestParseLSPLocationsNull(t *testing.T) {
	locs := parseLSPLocations(json.RawMessage("null"))
	if len(locs) != 0 {
		t.Fatalf("expected 0 locations, got %d", len(locs))
	}
}

// TestParseLSPLocationsSingle verifies parsing a single LSP Location.
func TestParseLSPLocationsSingle(t *testing.T) {
	raw := json.RawMessage(`{"uri":"file:///foo.go","range":{"start":{"line":9,"character":4}}}`)
	locs := parseLSPLocations(raw)
	if len(locs) != 1 {
		t.Fatalf("expected 1 location, got %d", len(locs))
	}
	if locs[0].File != "/foo.go" {
		t.Errorf("expected file /foo.go, got %s", locs[0].File)
	}
	if locs[0].Line != 10 || locs[0].Column != 5 {
		t.Errorf("expected 10:5, got %d:%d", locs[0].Line, locs[0].Column)
	}
}

// TestParseLSPLocationsArray verifies parsing an array of LSP Locations.
func TestParseLSPLocationsArray(t *testing.T) {
	raw := json.RawMessage(`[
		{"uri":"file:///a.go","range":{"start":{"line":0,"character":0}}},
		{"uri":"file:///b.go","range":{"start":{"line":5,"character":10}}}
	]`)
	locs := parseLSPLocations(raw)
	if len(locs) != 2 {
		t.Fatalf("expected 2 locations, got %d", len(locs))
	}
	if locs[1].Line != 6 || locs[1].Column != 11 {
		t.Errorf("expected 6:11, got %d:%d", locs[1].Line, locs[1].Column)
	}
}

// TestExtractHoverContent verifies hover content extraction from various formats.
func TestExtractHoverContent(t *testing.T) {
	tests := []struct {
		name   string
		input  any
		expect string
	}{
		{"nil", nil, ""},
		{"string", "func main()", "func main()"},
		{"markup", map[string]any{"kind": "markdown", "value": "```go\nfunc main()\n```"}, "```go\nfunc main()\n```"},
		{"array", []any{"one", map[string]any{"value": "two"}}, "one\ntwo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractHoverContent(tt.input)
			if got != tt.expect {
				t.Errorf("expected %q, got %q", tt.expect, got)
			}
		})
	}
}

// TestFileURIRoundTrip verifies fileURI and uriToFile are inverses.
func TestFileURIRoundTrip(t *testing.T) {
	path := "/tmp/test/foo.go"
	uri := fileURI(path)
	back := uriToFile(uri)
	if back != path {
		t.Errorf("round trip failed: %q -> %q -> %q", path, uri, back)
	}
}

// TestPoolClose verifies that closing an empty pool doesn't panic.
func TestPoolClose(t *testing.T) {
	pool := NewPool()
	pool.Close() // Should not panic.
}

// -- test helpers --

// nilLSPAdapter is a test adapter that returns nil for LSPCommand.
type nilLSPAdapter struct{ adapters.CppAdapter }

func (a *nilLSPAdapter) LSPCommand() []string  { return nil }
func (a *nilLSPAdapter) LSPLanguageID() string { return "test" }
func (a *nilLSPAdapter) Extensions() []string  { return []string{"test"} }

// fakeLSPAdapter is a test adapter that returns a custom LSP command.
type fakeLSPAdapter struct {
	adapters.CppAdapter
	cmd []string
}

func (a *fakeLSPAdapter) LSPCommand() []string  { return a.cmd }
func (a *fakeLSPAdapter) LSPLanguageID() string { return "fake" }

// TestFileURIIsFileURL pins the encoding: slashes stay slashes.
func TestFileURIIsFileURL(t *testing.T) {
	if got := fileURI("/tmp/test/foo.go"); got != "file:///tmp/test/foo.go" {
		t.Fatalf("fileURI = %q, want file:///tmp/test/foo.go", got)
	}
	if got := uriToFile("file:///tmp/test/foo.go"); got != "/tmp/test/foo.go" {
		t.Fatalf("uriToFile = %q", got)
	}
	if got := fileURI("/tmp/a b/c.go"); got != "file:///tmp/a%20b/c.go" {
		t.Fatalf("fileURI with a space = %q", got)
	}
}

// TestDiagnosticsTimeoutIsAnError: a server that never publishes is not a
// clean file.
func TestDiagnosticsTimeoutIsAnError(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	defer serverEnd.Close()
	go io.Copy(io.Discard, serverEnd) //nolint:errcheck // a server that reads and never answers
	c := &Client{conn: newConn(clientEnd), langID: "go", versions: map[string]int{}, utf8: true}
	f := filepath.Join(t.TempDir(), "x.go")
	if err := os.WriteFile(f, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags, err := c.diagnostics(context.Background(), f, 200*time.Millisecond)
	if err == nil {
		t.Fatalf("diagnostics with no publication returned %v and no error", diags)
	}
}

// High 4: a file that changed after the server last heard about it is
// refused, so offsets computed for the old bytes never land on the new.
func TestReadUnchangedRefusesEditedFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.go")
	if err := os.WriteFile(f, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(f)
	c := &Client{watched: map[string]time.Time{f: info.ModTime()}}
	if _, err := c.ReadUnchanged(f); err != nil {
		t.Fatalf("unchanged file refused: %v", err)
	}
	later := info.ModTime().Add(time.Second)
	if err := os.WriteFile(f, []byte("package x\n\nvar moved = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(f, later, later)
	if _, err := c.ReadUnchanged(f); !errors.Is(err, ErrChangedUnderServer) {
		t.Fatalf("edited file: err = %v, want ErrChangedUnderServer", err)
	}
}

// Medium 9: a server that stops reading cannot hold a write forever.
func TestWriteToStalledServerTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the write timeout")
	}
	clientEnd, serverEnd := net.Pipe() // nobody reads serverEnd
	defer serverEnd.Close()
	c := newConn(clientEnd)
	start := time.Now()
	err := c.notify("x", map[string]any{"pad": strings.Repeat("y", 1<<16)})
	if err == nil {
		t.Fatal("write to a stalled server returned no error")
	}
	if d := time.Since(start); d > writeTimeout+5*time.Second {
		t.Fatalf("write took %s", d)
	}
}

// Re-check 4: a file the server was never told about is refused too.
func TestReadUnchangedRefusesFileOutsideSnapshot(t *testing.T) {
	f := filepath.Join(t.TempDir(), "new.go")
	if err := os.WriteFile(f, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Client{watched: map[string]time.Time{}}
	if _, err := c.ReadUnchanged(f); !errors.Is(err, ErrChangedUnderServer) {
		t.Fatalf("file absent from the snapshot: err = %v, want ErrChangedUnderServer", err)
	}
}
