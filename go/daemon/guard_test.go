// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const guardTestAddr = "127.0.0.1:8765"

// TestServeHandlerRejectsRebindingHost is the wiring oracle: the guard has
// to be on the path a real request takes to /mcp, not merely available.
func TestServeHandlerRejectsRebindingHost(t *testing.T) {
	srv := New("test")
	defer func() { _ = srv.Shutdown() }()

	handler, err := srv.serveHandler(guardTestAddr)
	if err != nil {
		t.Fatalf("serveHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, mcpEndpointPath,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Host = "evil.example:8765"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Host: evil.example → %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestServeHandlerAcceptsLoopbackHost(t *testing.T) {
	srv := New("test")
	defer func() { _ = srv.Shutdown() }()

	handler, err := srv.serveHandler(guardTestAddr)
	if err != nil {
		t.Fatalf("serveHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, mcpEndpointPath,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Host = guardTestAddr
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("loopback Host was rejected: %d %s", rec.Code, rec.Body.String())
	}
}
