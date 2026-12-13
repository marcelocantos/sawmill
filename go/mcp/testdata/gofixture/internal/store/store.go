// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"io/fs"
	"os"
)

// Store is a database handle.
type Store struct{ path string }

// Open returns a store at path.
func Open(path string) (*Store, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrPermission) {
		return nil, err
	}
	return &Store{path: path}, nil
}

// DBPath returns the database file.
func (s *Store) DBPath() string { return s.path }

func (s *Store) Describe() string { return "store at " + s.DBPath() }

// Engine wraps a store.
type Engine struct{ store *Store }

// Path is the engine's database path.
func (e *Engine) Path() string { return e.store.DBPath() }
