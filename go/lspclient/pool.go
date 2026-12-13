// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lspclient

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/marcelocantos/sawmill/adapters"
)

// Pool manages LSP clients per (language, project root) pair.
type Pool struct {
	mu      sync.Mutex
	clients map[poolKey]*Client
}

type poolKey struct {
	language string
	root     string
}

// NewPool creates a new empty Pool.
func NewPool() *Pool {
	return &Pool{
		clients: make(map[poolKey]*Client),
	}
}

// Get returns an existing LSP client for the adapter's language in the given
// root directory, or launches a new one. Returns nil if the adapter's
// LSPCommand() is nil or the server binary cannot be found or started; use
// GetErr to learn which.
func (p *Pool) Get(adapter adapters.LanguageAdapter, root string) *Client {
	c, _ := p.GetErr(adapter, root)
	return c
}

// GetErr is Get with the reason a client is unavailable.
func (p *Pool) GetErr(adapter adapters.LanguageAdapter, root string) (*Client, error) {
	cmd := adapter.LSPCommand()
	if len(cmd) == 0 {
		return nil, fmt.Errorf("no LSP server configured for %s", adapter.LSPLanguageID())
	}

	bin, err := FindBinary(cmd[0])
	if err != nil {
		return nil, err
	}
	cmd = append([]string{bin}, cmd[1:]...)

	langID := adapter.LSPLanguageID()
	key := poolKey{language: langID, root: root}

	p.mu.Lock()
	defer p.mu.Unlock()

	if c, ok := p.clients[key]; ok {
		if c.Alive() {
			return c, nil
		}
		// The server died (crash, OOM, killed). Start a fresh one rather
		// than failing every later request on a closed pipe.
		_ = c.Close()
		delete(p.clients, key)
	}

	c, err := NewClient(cmd, root, langID)
	if err != nil {
		return nil, err
	}

	p.clients[key] = c
	return c, nil
}

// FindBinary resolves an LSP server binary. PATH comes first; after that the
// places Go and Homebrew install tools, because a daemon started by launchd
// has a minimal PATH that omits ~/go/bin, where `go install` puts gopls.
func FindBinary(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	var dirs []string
	if gobin := os.Getenv("GOBIN"); gobin != "" {
		dirs = append(dirs, gobin)
	}
	if gopath := os.Getenv("GOPATH"); gopath != "" {
		for _, d := range filepath.SplitList(gopath) {
			dirs = append(dirs, filepath.Join(d, "bin"))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "go", "bin"))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("LSP server %q not found on PATH or in %v", name, dirs)
}

// Close shuts down all managed LSP clients.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for key, c := range p.clients {
		_ = c.Close()
		delete(p.clients, key)
	}
}
