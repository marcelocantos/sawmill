// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package testhome isolates Sawmill's persistent state in test binaries.
package testhome

import (
	"os"
	"path/filepath"
	"testing"
)

// pinGoEnv fixes the Go toolchain's locations to the real home's before HOME
// moves. Tests that drive gopls or `go build` would otherwise get an empty
// module cache under the disposable home, and fill it with read-only files
// that RemoveAll cannot delete.
func pinGoEnv() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	setDefault := func(key, value string) {
		if os.Getenv(key) == "" {
			_ = os.Setenv(key, value)
		}
	}
	if cfg, err := os.UserConfigDir(); err == nil {
		setDefault("GOENV", filepath.Join(cfg, "go", "env"))
	}
	setDefault("GOPATH", filepath.Join(home, "go"))
	setDefault("GOMODCACHE", filepath.Join(filepath.SplitList(os.Getenv("GOPATH"))[0], "pkg", "mod"))
	if cache, err := os.UserCacheDir(); err == nil {
		setDefault("GOCACHE", filepath.Join(cache, "go-build"))
	}
}

func Run(m *testing.M) {
	pinGoEnv()
	home, err := os.MkdirTemp("", "sawmill-test-home-*")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(home); err != nil {
			panic(err)
		}
	}()
	for key, value := range map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_CACHE_HOME":  filepath.Join(home, "cache"),
		"XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"XDG_DATA_HOME":   filepath.Join(home, "share"),
		"JEVONS_HOME":     filepath.Join(home, "jevons"),
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	m.Run()
}
