// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

// TestDefaultSurfaceIsCore checks what a client sees by default: the core
// tools only, each described, each taking root.
func TestDefaultSurfaceIsCore(t *testing.T) {
	t.Setenv(AllToolsEnv, "")
	srv := server.NewMCPServer("sawmill", "test", server.WithToolCapabilities(false))
	RegisterTools(srv, func(context.Context) *Handler { return NewHandler() })
	tools := srv.ListTools()
	if len(tools) != len(CoreTools) {
		t.Fatalf("default surface has %d tools, want the %d core tools", len(tools), len(CoreTools))
	}
	if len(CoreTools) > 11 {
		t.Errorf("core set has %d tools; keep it at about 10", len(CoreTools))
	}
	for _, name := range CoreTools {
		st, ok := tools[name]
		if !ok {
			t.Errorf("core tool %s not registered", name)
			continue
		}
		if st.Tool.Description != coreDescriptions[name] {
			t.Errorf("%s does not carry its core description", name)
		}
		if _, ok := st.Tool.InputSchema.Properties["root"]; !ok {
			t.Errorf("%s does not take root", name)
		}
	}

	t.Setenv(AllToolsEnv, "all")
	srv = server.NewMCPServer("sawmill", "test", server.WithToolCapabilities(false))
	RegisterTools(srv, func(context.Context) *Handler { return NewHandler() })
	if n := len(srv.ListTools()); n != len(Definitions()) {
		t.Errorf("SAWMILL_TOOLS=all registers %d tools, want all %d", n, len(Definitions()))
	}
}
