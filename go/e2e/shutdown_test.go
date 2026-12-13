//go:build darwin || linux

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/daemon"
	"github.com/marcelocantos/sawmill/paths"
)

// Signal a disposable daemon with a live MCP session, not the test runner.
func TestSIGTERMClosesStores(t *testing.T) {
	const child = "SAWMILL_TEST_CHILD_ADDR"
	if addr := os.Getenv(child); addr != "" {
		if err := daemon.New("test").Start(addr); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Setenv("HOME", t.TempDir())
	addr := freePort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIGTERMClosesStores$")
	cmd.Env = append(os.Environ(), child+"="+addr)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	url := "http://" + addr + "/mcp"
	for {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(20 * time.Millisecond)
	}
	c := dialClient(t, url)
	var stores []string
	for range 2 {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "lib.go"), []byte("package example\nfunc F(){}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		callTool(t, c, "parse", map[string]any{"path": root})
		path := paths.StorePath(root)
		if _, err := os.Stat(path + "-wal"); err != nil {
			t.Fatal(err)
		}
		stores = append(stores, path)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, path := range stores {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
				t.Fatalf("orphan %s%s: %v", path, suffix, err)
			}
		}
	}
}
