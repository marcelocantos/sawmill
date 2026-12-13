// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

package endpoint

import (
	"os"
	"path/filepath"
)

// DefaultDir shares its name with backup.DefaultDir and must never be
// touched by a rename of that one.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".fixture"), nil
}

func SocketPath() (string, error) {
	dir, err := DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "sock"), nil
}

// ConfigPath is beside the socket.
func ConfigPath() string {
	dir, _ := DefaultDir()
	return filepath.Join(dir, "config.json")
}
