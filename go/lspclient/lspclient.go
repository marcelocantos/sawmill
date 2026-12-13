// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package lspclient provides a client for Language Server Protocol servers.
// It manages LSP server processes and provides methods for common LSP queries
// (hover, definition, references, diagnostics).
package lspclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Location represents a source location returned by LSP.
type Location struct {
	File   string `json:"file"`
	Line   uint32 `json:"line"`   // 1-based
	Column uint32 `json:"column"` // 1-based
}

// Diagnostic represents an LSP diagnostic message.
type Diagnostic struct {
	File     string `json:"file"`
	Line     uint32 `json:"line"`
	Column   uint32 `json:"column"`
	Severity string `json:"severity"`         // "error", "warning", "info", "hint"
	Code     string `json:"code,omitempty"`   // LSP diagnostic code (e.g. gopls "UnusedImport", TS "2304")
	Source   string `json:"source,omitempty"` // Producing tool (e.g. "gopls", "tsserver", "compiler")
	Message  string `json:"message"`
}

// Client manages a single LSP server process for one language+root pair.
type Client struct {
	cmd     *exec.Cmd
	conn    *conn
	langID  string
	root    string
	rootURI string
	mu      sync.Mutex
	// versions counts didOpen generations per URI, so a diagnostics wait can
	// tell this open's publication from an earlier one.
	versions map[string]int
	// utf8 is true when the server agreed to UTF-8 positions; otherwise
	// columns are UTF-16 code units and are converted at the boundary.
	utf8 bool
	// watched is the last-seen modification time of every file the server
	// cares about (see watchMatch). SyncFiles diffs the disk against it and
	// reports changes, because a server that is not told about an edit
	// answers from the bytes it read before the edit.
	watched map[string]time.Time
}

// DefaultTimeout bounds a single request. The first request on a large
// workspace waits for the server's initial load, which can take tens of
// seconds; anything longer than this is treated as a hung server.
const DefaultTimeout = 120 * time.Second

// stdioPipe combines process stdin (writer) and stdout (reader) into an
// io.ReadWriteCloser suitable for JSON-RPC framing.
type stdioPipe struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p *stdioPipe) Close() error {
	var firstErr error
	for _, c := range p.closers {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// NewClient launches an LSP server subprocess, initializes the connection, and
// returns a ready-to-use Client. Returns an error if the process cannot be
// started or the initialize handshake fails.
func NewClient(command []string, rootDir, langID string) (*Client, error) {
	if len(command) == 0 {
		return nil, fmt.Errorf("empty LSP command")
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolving root dir: %w", err)
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = absRoot
	cmd.Stderr = io.Discard

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting LSP server %v: %w", command, err)
	}

	rwc := &stdioPipe{
		Reader:  stdout,
		Writer:  stdin,
		closers: []io.Closer{stdin, stdout},
	}

	c := &Client{
		cmd:      cmd,
		conn:     newConn(rwc),
		langID:   langID,
		root:     absRoot,
		rootURI:  fileURI(absRoot),
		versions: make(map[string]int),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.initialize(ctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("LSP initialize: %w", err)
	}
	// Seed the watch snapshot now, so an edit made between start-up and the
	// first request is still reported.
	if watchMatch(langID) != nil {
		c.watched = c.scanWatched()
	}

	return c, nil
}

// Root returns the absolute directory the server was started for.
func (c *Client) Root() string { return c.root }

// Alive reports whether the server process's connection is still open.
func (c *Client) Alive() bool {
	select {
	case <-c.conn.done:
		return false
	default:
		return true
	}
}

// initialize sends the LSP initialize request and initialized notification.
func (c *Client) initialize(ctx context.Context) error {
	params := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   c.rootURI,
		"workspaceFolders": []map[string]any{
			{"uri": c.rootURI, "name": filepath.Base(c.root)},
		},
		"capabilities": map[string]any{
			"general": map[string]any{
				"positionEncodings": []string{"utf-8", "utf-16"},
			},
			"workspace": map[string]any{
				"configuration":    true,
				"workspaceFolders": true,
				"workspaceEdit":    map[string]any{"documentChanges": true},
				"didChangeWatchedFiles": map[string]any{
					"dynamicRegistration": false,
				},
			},
			"textDocument": map[string]any{
				"hover": map[string]any{
					"contentFormat": []string{"plaintext", "markdown"},
				},
				"definition":         map[string]any{},
				"references":         map[string]any{},
				"implementation":     map[string]any{},
				"rename":             map[string]any{"prepareSupport": true},
				"publishDiagnostics": map[string]any{"versionSupport": true},
				"synchronization":    map[string]any{},
			},
		},
	}

	var result struct {
		Capabilities struct {
			PositionEncoding string `json:"positionEncoding"`
		} `json:"capabilities"`
	}
	if err := c.conn.callCtx(ctx, "initialize", params, &result); err != nil {
		return err
	}
	c.utf8 = result.Capabilities.PositionEncoding == "utf-8"

	return c.conn.notify("initialized", map[string]any{})
}

// withOpen opens file in the server, runs fn, and closes it again. Closing
// matters: an open document is an overlay the server prefers to the disk, so
// one left open would answer every later request from stale bytes.
func (c *Client) withOpen(file string, fn func(uri string, content []byte, version int) error) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading %s: %w", file, err)
	}
	uri := fileURI(file)
	c.versions[uri]++
	version := c.versions[uri]
	if err := c.conn.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": c.langID,
			"version":    version,
			"text":       string(content),
		},
	}); err != nil {
		return fmt.Errorf("didOpen %s: %w", file, err)
	}
	defer func() {
		_ = c.conn.notify("textDocument/didClose", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		})
	}()
	return fn(uri, content, version)
}

// position converts a 1-based line and 1-based byte column into an LSP
// position in the server's encoding.
func (c *Client) position(content []byte, line, col uint32) map[string]any {
	character := col - 1
	if !c.utf8 {
		character = uint32(utf16Units(lineText(content, int(line)-1), int(col)-1))
	}
	return map[string]any{"line": line - 1, "character": character}
}

func (c *Client) ensureContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}

// Hover returns the hover information at the given position, or "" if none.
// Line and column are 1-based; the column counts bytes.
func (c *Client) Hover(ctx context.Context, file string, line, col uint32) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := c.ensureContext(ctx)
	defer cancel()
	c.syncLocked()

	var text string
	err := c.withOpen(file, func(uri string, content []byte, _ int) error {
		var result struct {
			Contents any `json:"contents"`
		}
		if err := c.conn.callCtx(ctx, "textDocument/hover", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     c.position(content, line, col),
		}, &result); err != nil {
			return err
		}
		text = extractHoverContent(result.Contents)
		return nil
	})
	return text, err
}

// Definition returns the definition locations for the symbol at the given position.
func (c *Client) Definition(ctx context.Context, file string, line, col uint32) ([]Location, error) {
	return c.locations(ctx, "textDocument/definition", file, line, col, nil)
}

// Implementation returns the implementations of the symbol at the given
// position: for an interface method, the concrete methods; for a concrete
// method, the interface methods it satisfies.
func (c *Client) Implementation(ctx context.Context, file string, line, col uint32) ([]Location, error) {
	return c.locations(ctx, "textDocument/implementation", file, line, col, nil)
}

// References returns all reference locations for the symbol at the given
// position, including its declaration.
func (c *Client) References(ctx context.Context, file string, line, col uint32) ([]Location, error) {
	return c.ReferencesOpts(ctx, file, line, col, true)
}

// ReferencesOpts is References with control over whether the declaration
// itself is listed.
func (c *Client) ReferencesOpts(ctx context.Context, file string, line, col uint32, includeDecl bool) ([]Location, error) {
	return c.locations(ctx, "textDocument/references", file, line, col, map[string]any{
		"context": map[string]any{"includeDeclaration": includeDecl},
	})
}

func (c *Client) locations(ctx context.Context, method, file string, line, col uint32, extra map[string]any) ([]Location, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := c.ensureContext(ctx)
	defer cancel()
	c.syncLocked()

	var locs []Location
	err := c.withOpen(file, func(uri string, content []byte, _ int) error {
		params := map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     c.position(content, line, col),
		}
		for k, v := range extra {
			params[k] = v
		}
		var raw json.RawMessage
		if err := c.conn.callCtx(ctx, method, params, &raw); err != nil {
			return err
		}
		locs = c.byteColumns(parseLSPLocations(raw))
		return nil
	})
	return locs, err
}

// byteColumns converts UTF-16 columns in locs to byte columns.
func (c *Client) byteColumns(locs []Location) []Location {
	if c.utf8 {
		return locs
	}
	cache := map[string][]byte{}
	for i := range locs {
		content, ok := cache[locs[i].File]
		if !ok {
			content, _ = os.ReadFile(locs[i].File)
			cache[locs[i].File] = content
		}
		text := lineText(content, int(locs[i].Line)-1)
		locs[i].Column = uint32(byteOffsetForUTF16(text, int(locs[i].Column)-1)) + 1
	}
	return locs
}

// TextEdit is one replacement in a file, as byte offsets into the file's
// current content.
type TextEdit struct {
	Start, End uint
	NewText    string
}

// RenameResult is a server's rename: edits per absolute file path, as byte
// offsets into Sources[path], the bytes the offsets were computed against.
// A caller builds its change from Sources, never from a later read, so an
// edit can only ever land on the text the server saw.
type RenameResult struct {
	Edits   map[string][]TextEdit
	Sources map[string][]byte
}

// Rename asks the server to rename the symbol at the given position. The
// server refuses renames that would not type-check (a conflict, a name in
// another module); that refusal comes back as the error. So does any edited
// file that changed on disk after the server was last told about it.
func (c *Client) Rename(ctx context.Context, file string, line, col uint32, newName string) (*RenameResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := c.ensureContext(ctx)
	defer cancel()
	c.syncLocked()

	out := &RenameResult{Edits: map[string][]TextEdit{}, Sources: map[string][]byte{}}
	err := c.withOpen(file, func(uri string, content []byte, _ int) error {
		var raw struct {
			Changes         map[string][]lspTextEdit `json:"changes"`
			DocumentChanges []struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Edits []lspTextEdit `json:"edits"`
				Kind  string        `json:"kind"`
			} `json:"documentChanges"`
		}
		if err := c.conn.callCtx(ctx, "textDocument/rename", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     c.position(content, line, col),
			"newName":      newName,
		}, &raw); err != nil {
			return err
		}
		byURI := map[string][]lspTextEdit{}
		for u, edits := range raw.Changes {
			byURI[u] = append(byURI[u], edits...)
		}
		for _, dc := range raw.DocumentChanges {
			if dc.Kind != "" {
				return fmt.Errorf("rename needs a file operation (%s), which sawmill does not apply", dc.Kind)
			}
			byURI[dc.TextDocument.URI] = append(byURI[dc.TextDocument.URI], dc.Edits...)
		}
		for u, edits := range byURI {
			path := uriToFile(u)
			src, err := c.readUnchanged(path)
			if err != nil {
				return err
			}
			out.Sources[path] = src
			starts := lineStarts(src)
			for _, e := range edits {
				out.Edits[path] = append(out.Edits[path], TextEdit{
					Start:   c.offset(src, starts, e.Range.Start.Line, e.Range.Start.Character),
					End:     c.offset(src, starts, e.Range.End.Line, e.Range.End.Character),
					NewText: e.NewText,
				})
			}
		}
		return nil
	})
	return out, err
}

type lspPos struct {
	Line      uint32 `json:"line"`
	Character uint32 `json:"character"`
}

type lspTextEdit struct {
	Range struct {
		Start lspPos `json:"start"`
		End   lspPos `json:"end"`
	} `json:"range"`
	NewText string `json:"newText"`
}

// offset converts an LSP position to a byte offset into src.
func (c *Client) offset(src []byte, starts []int, line, character uint32) uint {
	if int(line) >= len(starts) {
		return uint(len(src))
	}
	start := starts[line]
	if c.utf8 {
		off := start + int(character)
		if off > len(src) {
			off = len(src)
		}
		return uint(off)
	}
	return uint(start + byteOffsetForUTF16(lineText(src, int(line)), int(character)))
}

// ErrChangedUnderServer means a file changed on disk after the server was
// last told about it, so positions the server computed may not match it.
var ErrChangedUnderServer = errors.New("file changed on disk while the language server was answering; retry")

// readUnchanged reads path and confirms it is the version the server last
// heard about: its modification time still matches the watch snapshot taken
// before the request. Without that check an edit made between the server's
// answer and this read would receive offsets computed for other bytes.
func (c *Client) readUnchanged(path string) ([]byte, error) {
	before, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		return nil, fmt.Errorf("%s: %w", path, ErrChangedUnderServer)
	}
	if c.watched != nil {
		// A file missing from the snapshot is one the server was never told
		// about (created since, or outside the root): nothing vouches that
		// the server's offsets fit it.
		seen, ok := c.watched[path]
		if !ok || !seen.Equal(before.ModTime()) {
			return nil, fmt.Errorf("%s: %w", path, ErrChangedUnderServer)
		}
	}
	return src, nil
}

// ReadUnchanged is readUnchanged for callers outside a request: it reads a
// file the server answered about and refuses if it changed since.
func (c *Client) ReadUnchanged(path string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readUnchanged(path)
}

// Diagnostics collects diagnostics for the given file. It opens the file and
// waits for the server to publish diagnostics for this open. A server that
// publishes nothing within the wait is an error, not an empty result: an
// empty list means the server looked and found nothing.
func (c *Client) Diagnostics(ctx context.Context, file string) ([]Diagnostic, error) {
	return c.diagnostics(ctx, file, 15*time.Second)
}

func (c *Client) diagnostics(ctx context.Context, file string, wait time.Duration) ([]Diagnostic, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	c.syncLocked()

	var diags []Diagnostic
	err := c.withOpen(file, func(uri string, _ []byte, version int) error {
		timeout := time.After(wait)
		for {
			select {
			case notif := <-c.conn.notifications:
				if notif.Method != "textDocument/publishDiagnostics" {
					continue
				}
				d, v, ok := parseDiagnosticsNotification(notif.Params, uri, file)
				if !ok || (v != 0 && v != version) {
					continue
				}
				diags = c.diagnosticByteColumns(d)
				return nil
			case <-timeout:
				return fmt.Errorf("no diagnostics published for %s within %s", file, wait)
			case <-c.conn.done:
				return fmt.Errorf("LSP server exited while waiting for diagnostics")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	return diags, err
}

func (c *Client) diagnosticByteColumns(diags []Diagnostic) []Diagnostic {
	if c.utf8 || len(diags) == 0 {
		return diags
	}
	content, _ := os.ReadFile(diags[0].File)
	for i := range diags {
		text := lineText(content, int(diags[i].Line)-1)
		diags[i].Column = uint32(byteOffsetForUTF16(text, int(diags[i].Column)-1)) + 1
	}
	return diags
}

// SyncFiles reports to the server every watched file created, changed or
// deleted on disk since the last sync. Every request does this first, so an
// edit made outside sawmill (Edit, sed, git checkout) is visible to the very
// next query.
func (c *Client) SyncFiles() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncLocked()
}

func (c *Client) syncLocked() {
	if c.watched == nil {
		return
	}
	now := c.scanWatched()
	var changes []map[string]any
	for path, mt := range now {
		old, ok := c.watched[path]
		switch {
		case !ok:
			changes = append(changes, map[string]any{"uri": fileURI(path), "type": 1})
		case !old.Equal(mt):
			changes = append(changes, map[string]any{"uri": fileURI(path), "type": 2})
		}
	}
	for path := range c.watched {
		if _, ok := now[path]; !ok {
			changes = append(changes, map[string]any{"uri": fileURI(path), "type": 3})
		}
	}
	c.watched = now
	if len(changes) > 0 {
		_ = c.conn.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": changes})
	}
}

// scanWatched walks the root for files the server watches.
func (c *Client) scanWatched() map[string]time.Time {
	match := watchMatch(c.langID)
	out := map[string]time.Time{}
	_ = filepath.WalkDir(c.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != c.root && (strings.HasPrefix(name, ".") || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !match(d.Name()) {
			return nil
		}
		if info, err := d.Info(); err == nil {
			out[path] = info.ModTime()
		}
		return nil
	})
	return out
}

// watchMatch returns the file-name predicate for files whose changes the
// language's server must hear about, or nil for languages sawmill does not
// keep in sync.
func watchMatch(langID string) func(name string) bool {
	switch langID {
	case "go":
		return func(name string) bool {
			switch name {
			case "go.mod", "go.sum", "go.work", "go.work.sum":
				return true
			}
			return strings.HasSuffix(name, ".go")
		}
	}
	return nil
}

// Close sends shutdown + exit and kills the process after a timeout.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Best-effort shutdown handshake.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = c.conn.callCtx(ctx, "shutdown", nil, nil)
	cancel()
	_ = c.conn.notify("exit", nil)
	_ = c.conn.close()

	// Give the process 2s to exit gracefully.
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = c.cmd.Process.Kill()
		<-done
	}
	return nil
}

// fileURI converts a file path to a file:// URI. Slashes stay slashes; only
// characters that are not allowed in a URI path are escaped.
func fileURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String()
}

// uriToFile converts a file:// URI back to a file path.
func uriToFile(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return uri
	}
	return filepath.FromSlash(u.Path)
}

// lineStarts returns the byte offset of the start of each line in src.
func lineStarts(src []byte) []int {
	starts := []int{0}
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineText returns the bytes of the 0-based line in src, without its newline.
func lineText(src []byte, line int) []byte {
	for i := 0; i < line; i++ {
		nl := bytes.IndexByte(src, '\n')
		if nl < 0 {
			return nil
		}
		src = src[nl+1:]
	}
	if nl := bytes.IndexByte(src, '\n'); nl >= 0 {
		return src[:nl]
	}
	return src
}

// utf16Units counts the UTF-16 code units in the first byteCol bytes of line.
func utf16Units(line []byte, byteCol int) int {
	if byteCol > len(line) {
		byteCol = len(line)
	}
	n := 0
	for _, r := range string(line[:byteCol]) {
		n += len(utf16.Encode([]rune{r}))
	}
	return n
}

// byteOffsetForUTF16 converts a UTF-16 column on line to a byte column.
func byteOffsetForUTF16(line []byte, units int) int {
	n := 0
	for i, r := range string(line) {
		if n >= units {
			return i
		}
		n += len(utf16.Encode([]rune{r}))
	}
	return len(line)
}

// extractHoverContent extracts text from LSP hover response contents, which
// can be a string, {kind, value} object, or an array of such.
func extractHoverContent(contents any) string {
	if contents == nil {
		return ""
	}
	switch v := contents.(type) {
	case string:
		return v
	case map[string]any:
		if val, ok := v["value"].(string); ok {
			return val
		}
	case []any:
		var parts []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				parts = append(parts, s)
			} else if m, ok := item.(map[string]any); ok {
				if val, ok := m["value"].(string); ok {
					parts = append(parts, val)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return fmt.Sprintf("%v", contents)
}

// lspLocation is the wire format for LSP Location.
type lspLocation struct {
	URI   string `json:"uri"`
	Range struct {
		Start struct {
			Line      uint32 `json:"line"`
			Character uint32 `json:"character"`
		} `json:"start"`
	} `json:"range"`
}

// parseLSPLocations parses an LSP response that may be a single Location,
// an array of Locations, or null.
func parseLSPLocations(raw json.RawMessage) []Location {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	// Try as array first.
	var arr []lspLocation
	if err := json.Unmarshal(raw, &arr); err == nil {
		var locs []Location
		for _, l := range arr {
			locs = append(locs, Location{
				File:   uriToFile(l.URI),
				Line:   l.Range.Start.Line + 1,
				Column: l.Range.Start.Character + 1,
			})
		}
		return locs
	}

	// Try as single location.
	var single lspLocation
	if err := json.Unmarshal(raw, &single); err == nil && single.URI != "" {
		return []Location{{
			File:   uriToFile(single.URI),
			Line:   single.Range.Start.Line + 1,
			Column: single.Range.Start.Character + 1,
		}}
	}

	return nil
}

// parseDiagnosticsNotification extracts diagnostics from a publishDiagnostics
// notification params.
//
// ok is false when the notification is for another file. version is the
// document version the diagnostics describe, or 0 if the server sent none.
func parseDiagnosticsNotification(params any, targetURI, filePath string) (diags []Diagnostic, version int, ok bool) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, 0, false
	}

	// LSP Diagnostic.code is `integer | string`; capture as RawMessage so we
	// can normalise both forms into a string field.
	var p struct {
		URI         string `json:"uri"`
		Version     int    `json:"version"`
		Diagnostics []struct {
			Range struct {
				Start struct {
					Line      uint32 `json:"line"`
					Character uint32 `json:"character"`
				} `json:"start"`
			} `json:"range"`
			Severity int             `json:"severity"`
			Code     json.RawMessage `json:"code"`
			Source   string          `json:"source"`
			Message  string          `json:"message"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, 0, false
	}

	// Only return diagnostics for the requested file.
	if p.URI != targetURI {
		return nil, 0, false
	}

	severityNames := map[int]string{
		1: "error",
		2: "warning",
		3: "info",
		4: "hint",
	}

	diags = []Diagnostic{}
	for _, d := range p.Diagnostics {
		sev := severityNames[d.Severity]
		if sev == "" {
			sev = "info"
		}
		diags = append(diags, Diagnostic{
			File:     filePath,
			Line:     d.Range.Start.Line + 1,
			Column:   d.Range.Start.Character + 1,
			Severity: sev,
			Code:     normaliseDiagnosticCode(d.Code),
			Source:   d.Source,
			Message:  d.Message,
		})
	}
	return diags, p.Version, true
}

// normaliseDiagnosticCode converts an LSP diagnostic code (which may be
// integer or string) to a canonical string form. Returns "" for absent
// or null codes.
func normaliseDiagnosticCode(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return n.String()
	}
	return ""
}
