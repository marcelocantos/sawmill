// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

// Package backup mirrors the shapes in mnemo's internal/backup that broke
// sawmill's Go verbs (🎯T117).
package backup

import (
	"os"
	"path/filepath"
)

// DefaultDir is the backup directory beside the database at dbPath.
func DefaultDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "backups")
}

// Retention says how many snapshots to keep.
type Retention struct{ Keep int }

// GCOldest removes snapshots beyond r.Keep.
func GCOldest(dir string, r Retention) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for i := 0; i < len(entries)-r.Keep; i++ {
		removed = append(removed, entries[i].Name())
	}
	return removed, nil
}

// StatusFile is where the last attempt is recorded.
func StatusFile(dbPath string) string {
	return filepath.Join(DefaultDir(dbPath), "status.json")
}

func Exists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}
