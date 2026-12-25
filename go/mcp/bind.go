// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// A sawmill call needs no prior parse (🎯T118). Every tool takes an optional
// root; failing that, an absolute path in the call's own arguments names the
// project; failing that, the client's workspace roots do. And every call
// first brings the model up to date with the disk, so an edit made a moment
// earlier by Edit, sed or git checkout is in the answer.

// pathArgs are the arguments, in order, that may carry an absolute path
// from which the project root can be inferred.
var pathArgs = []string{"path", "file", "from", "target_file", "source_file"}

// clientRootArg carries the client's workspace root into a call. Unlike
// root, it never switches a bound session.
const clientRootArg = "_client_root"

// bindTarget returns the directory a call names as its project: root if
// given, else the repository enclosing the first absolute path argument,
// else the client's workspace root.
func bindTarget(args map[string]any) string {
	if root := optString(args, "root"); root != "" {
		return root
	}
	defer delete(args, clientRootArg)
	for _, key := range pathArgs {
		v := optString(args, key)
		if v == "" || !filepath.IsAbs(v) {
			continue
		}
		if _, err := os.Stat(v); err == nil {
			return projectRootFor(v)
		}
	}
	return optString(args, clientRootArg)
}

// projectRootFor returns the project a path belongs to: the nearest
// enclosing directory holding .git, or, outside any repository, the path
// itself if it is a directory and its parent directory if it is a file.
func projectRootFor(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	start := abs
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		start = filepath.Dir(abs)
	}
	for d := start; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return start
}

// unbound reports whether the session has no model yet.
func (h *Handler) unbound() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.phase == nil
}

// autoBind binds the session to the project the call names, if it names one
// that differs from the bound model, and refreshes the bound model from
// disk. It returns failed=true with a message when binding was asked for and
// could not be done.
func (h *Handler) autoBind(tool string, args map[string]any) (string, bool) {
	explicit := optString(args, "root") != ""
	target := bindTarget(args)

	h.mu.Lock()
	defer h.mu.Unlock()

	if target != "" {
		abs, err := filepath.Abs(target)
		if err != nil {
			return fmt.Sprintf("resolving root %q: %v", target, err), true
		}
		if explicit {
			abs = projectRootFor(abs)
		}
		// An inferred root only binds an unbound session: a path argument
		// on a bound session is a filter, not a request to switch projects.
		if h.phase == nil || (explicit && h.phase.model.Root != abs) {
			if err := h.bindLocked(abs); err != nil {
				return fmt.Sprintf("binding %s: %v", abs, err), true
			}
		}
	}
	if h.phase != nil {
		if err := h.phase.model.Refresh(); err != nil {
			return fmt.Sprintf("refreshing %s: %v", h.phase.model.Root, err), true
		}
	}
	return "", false
}

// bindLocked loads root and makes it the session's model. h.mu is held.
func (h *Handler) bindLocked(root string) error {
	if h.phase != nil && h.phase.release != nil {
		h.phase.release()
	}
	h.phase = nil
	loader := h.loader
	if loader == nil {
		loader = directLoader
	}
	m, release, err := loader(root)
	if err != nil {
		return err
	}
	h.phase = &boundPhase{model: m, release: release}
	return nil
}

// clientRoot asks the MCP client for its workspace roots and returns the
// first local one, or "" if the client has none or does not answer quickly.
func clientRoot(ctx context.Context, srv *server.MCPServer) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	res, err := srv.RequestRoots(ctx, mcpgo.ListRootsRequest{})
	if err != nil || res == nil {
		return ""
	}
	for _, r := range res.Roots {
		u, err := url.Parse(r.URI)
		if err != nil || u.Scheme != "file" {
			continue
		}
		if info, err := os.Stat(u.Path); err == nil && info.IsDir() {
			return u.Path
		}
	}
	return ""
}
