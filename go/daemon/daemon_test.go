// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/sawmill/fdusage"
)

// writeTempGoFile creates a minimal Go source file in dir so the model has
// something to parse.
func writeTempGoFile(t *testing.T, dir string) {
	t.Helper()
	content := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(content), 0o644); err != nil {
		t.Fatalf("writing temp go file: %v", err)
	}
}

// freePort returns a port number that was free at the moment of the call.
// Best-effort — there's an inherent race between releasing it and binding it.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// startServer launches a sawmill HTTP MCP server on a free port and returns
// its base URL plus a teardown func.
func startServer(t *testing.T) string {
	t.Helper()

	addr := freePort(t)
	srv := New("test")
	srv.notify = func(string, noticeState) error { return nil }

	go func() {
		_ = srv.Start(addr)
	}()

	t.Cleanup(func() { _ = srv.Shutdown() })

	baseURL := "http://" + addr + "/mcp"
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL)
		if err == nil {
			resp.Body.Close()
			return baseURL
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not start in time")
	return ""
}

// dialClient connects an in-process streamable HTTP MCP client to baseURL
// and completes the initialize handshake.
func dialClient(t *testing.T, baseURL string) *mcpclient.Client {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(baseURL)
	if err != nil {
		t.Fatalf("NewStreamableHttpClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("client Start: %v", err)
	}

	initReq := mcpgo.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcpgo.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcpgo.Implementation{Name: "test", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// callTool invokes a tool and returns the textual result.
func callTool(t *testing.T, c *mcpclient.Client, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := mcpgo.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcpgo.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

// TestServerListAndCall verifies basic round-trip: list tools and call parse.
func TestServerListAndCall(t *testing.T) {
	projectDir := t.TempDir()
	writeTempGoFile(t, projectDir)

	baseURL := startServer(t)
	c := dialClient(t, baseURL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tools, err := c.ListTools(ctx, mcpgo.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) == 0 {
		t.Error("expected at least one tool")
	}

	text, isErr := callTool(t, c, "parse", map[string]any{"path": projectDir})
	if isErr {
		t.Errorf("parse returned error: %s", text)
	}
}

// TestSessionsShareModel verifies that two MCP sessions calling parse on the
// same project share the same underlying CodebaseModel via the pool.
func TestSessionsShareModel(t *testing.T) {
	projectDir := t.TempDir()
	writeTempGoFile(t, projectDir)

	baseURL := startServer(t)

	c1 := dialClient(t, baseURL)
	t1, isErr := callTool(t, c1, "parse", map[string]any{"path": projectDir})
	if isErr {
		t.Fatalf("parse 1: %s", t1)
	}

	c2 := dialClient(t, baseURL)
	t2, isErr := callTool(t, c2, "parse", map[string]any{"path": projectDir})
	if isErr {
		t.Fatalf("parse 2: %s", t2)
	}

	if t1 != t2 {
		t.Errorf("expected identical parse summaries:\n  1: %s\n  2: %s", t1, t2)
	}
}

// TestSessionsIndependentRoots verifies sessions on different roots don't see
// each other's symbols.
func TestSessionsIndependentRoots(t *testing.T) {
	projectA := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectA, "a.go"), []byte("package a\n\nfunc alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projectB := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectB, "b.go"), []byte("package b\n\nfunc beta() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseURL := startServer(t)

	cA := dialClient(t, baseURL)
	if text, isErr := callTool(t, cA, "parse", map[string]any{"path": projectA}); isErr {
		t.Fatalf("parse A: %s", text)
	}
	cB := dialClient(t, baseURL)
	if text, isErr := callTool(t, cB, "parse", map[string]any{"path": projectB}); isErr {
		t.Fatalf("parse B: %s", text)
	}

	findA, _ := callTool(t, cA, "find_symbol", map[string]any{"symbol": "alpha"})
	if !strings.Contains(findA, "alpha") {
		t.Errorf("expected alpha in project A, got: %s", findA)
	}
	findB, _ := callTool(t, cB, "find_symbol", map[string]any{"symbol": "alpha"})
	if !strings.Contains(findB, "not found") {
		t.Errorf("expected alpha not found in project B, got: %s", findB)
	}
}

// TestParseRequiresPath verifies that parse without a path errors when no
// model is loaded yet.
func TestParseRequiresPath(t *testing.T) {
	baseURL := startServer(t)
	c := dialClient(t, baseURL)

	text, isErr := callTool(t, c, "parse", map[string]any{})
	if !isErr {
		t.Errorf("expected error when parsing without a path, got: %s", text)
	}
}

// Two real MCP sessions share an unwatched model. A query that binds the
// second session must see the edit made since the first session loaded it.
func TestFirstMCPQueryRefreshesUnwatchedModel(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("kqueue uses one descriptor per file")
	}
	root := t.TempDir()
	for i := range 140 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file%d.txt", i)), []byte("watch filler\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	url := startServer(t)
	first, second := dialClient(t, url), dialClient(t, url)
	restrictDescriptors(t)
	parsed, failed := callTool(t, first, "parse", map[string]any{"path": root})
	if failed || !strings.Contains(parsed, "WARNING: not watching") {
		t.Fatalf("expected an unwatched model, got %s", parsed)
	}
	if err := os.WriteFile(filepath.Join(root, "new.go"), []byte("package p\nfunc AfterBinding() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, failed := callTool(t, second, "find_symbol", map[string]any{"root": root, "symbol": "AfterBinding"})
	if failed || !strings.Contains(found, "new.go") {
		t.Fatalf("first query did not see the file: %s", found)
	}
}

func TestMCPQueriesContinueAfterWatcherLosesCoverage(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("kqueue uses one descriptor per file")
	}
	testRoot := t.TempDir()
	root, incoming := filepath.Join(testRoot, "project"), filepath.Join(testRoot, "incoming")
	for _, dir := range []string{root, incoming} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 140 {
		if err := os.WriteFile(filepath.Join(incoming, fmt.Sprintf("file%d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	url := startServer(t)
	client := dialClient(t, url)
	restrictDescriptors(t)
	parsed, failed := callTool(t, client, "parse", map[string]any{"path": root})
	if failed || strings.Contains(parsed, "WARNING: not watching") {
		t.Fatalf("expected live coverage on the small tree, got %s", parsed)
	}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(incoming, moved); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		parsed, failed = callTool(t, client, "parse", nil)
		if failed {
			t.Fatalf("model stopped serving MCP: %s", parsed)
		}
		if strings.Contains(parsed, "WARNING: not watching") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("MCP did not report loss of watcher coverage")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := os.WriteFile(filepath.Join(moved, "current.go"), []byte("package p\nfunc AfterCoverageLoss() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, failed := callTool(t, client, "find_symbol", map[string]any{"symbol": "AfterCoverageLoss"})
	if failed || !strings.Contains(found, "current.go") {
		t.Fatalf("query did not see the edit after watcher loss: %s", found)
	}
}

func restrictDescriptors(t *testing.T) {
	t.Helper()
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	count, err := fdusage.Count()
	if err != nil {
		t.Fatal(err)
	}
	testLimit := limit
	testLimit.Cur = uint64(count + 80)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &testLimit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			t.Error(err)
		}
	})
}

// Each query crosses the real HTTP MCP boundary and scans a live filesystem.
// The fixture lives in library scope so debounce timing cannot mask a failure.
func TestQuerySurvivesFileCoverageChanges(t *testing.T) {
	baseURL := startServer(t)
	c := dialClient(t, baseURL)
	parent := t.TempDir()
	for _, change := range []string{"directory-to-file", "directory-to-symlink", "case-only-rename", "unreadable-source"} {
		t.Run(change, func(t *testing.T) {
			fixture := filepath.Join(parent, change)
			root := filepath.Join(fixture, "project")
			pkg := filepath.Join(root, "node_modules", "pkg")
			if err := os.MkdirAll(pkg, 0o755); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(pkg, "widget.js")
			for path, name := range map[string]string{source: "Widget", filepath.Join(root, "healthy.js"): "Healthy"} {
				if err := os.WriteFile(path, []byte("export function "+name+"() {}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			query := func(name string) string {
				t.Helper()
				result, failed := callTool(t, c, "find_symbol", map[string]any{"root": root, "symbol": name})
				if failed {
					t.Fatalf("query %s failed: %s", name, result)
				}
				return result
			}
			if got := query("Widget"); !strings.Contains(got, "pkg/widget.js") {
				t.Fatalf("initial query lacks the indexed file: %s", got)
			}

			outside := filepath.Join(fixture, "outside")
			switch change {
			case "directory-to-file", "directory-to-symlink":
				if err := os.Rename(pkg, outside); err != nil {
					t.Fatal(err)
				}
				if change == "directory-to-file" {
					if err := os.WriteFile(pkg, nil, 0o644); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink(outside, pkg); err != nil {
					t.Fatal(err)
				}
			case "case-only-rename":
				if err := os.Rename(source, filepath.Join(pkg, "Widget.js")); err != nil {
					t.Fatal(err)
				}
			case "unreadable-source":
				if err := os.Chmod(source, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadFile(source); !os.IsPermission(err) {
					t.Skipf("process can read a mode-000 file: %v", err)
				}
			}

			got := query("Healthy")
			if !strings.Contains(got, "healthy.js") {
				t.Fatalf("healthy source missing: %s", got)
			}
			if change == "unreadable-source" {
				if !strings.Contains(got, "WARNING") || !strings.Contains(got, "pkg/widget.js") {
					t.Errorf("query lacks a warning naming the unreadable file: %s", got)
				}
				parsed, failed := callTool(t, c, "parse", nil)
				if failed || !strings.Contains(parsed, "WARNING") || !strings.Contains(parsed, "pkg/widget.js") {
					t.Errorf("parse lacks a warning naming the unreadable file: %s", parsed)
				}
			}
			got = query("Widget")
			data, _, _ := strings.Cut(got, "WARNING")
			if strings.Contains(data, "pkg/widget.js") {
				t.Errorf("query still lists the excluded path: %s", got)
			}
			if change == "case-only-rename" && !strings.Contains(got, "pkg/Widget.js") {
				t.Errorf("query lacks the current spelling: %s", got)
			}
			if change == "unreadable-source" {
				if err := os.Chmod(source, 0o644); err != nil {
					t.Fatal(err)
				}
				if got := query("Widget"); !strings.Contains(got, "pkg/widget.js") || strings.Contains(got, "WARNING") {
					t.Errorf("query did not recover after restoring permissions: %s", got)
				}
			}
		})
	}
}
