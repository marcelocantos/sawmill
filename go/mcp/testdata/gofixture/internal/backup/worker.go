// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

package backup

import "os"

// Run collects garbage in the default directory.
func Run(dbPath string, keep int) error {
	if _, err := GCOldest(DefaultDir(dbPath), Retention{Keep: keep}); err != nil {
		return err
	}
	_, err := GCOldest(
		DefaultDir(dbPath),
		Retention{Keep: keep + 1},
	)
	return err
}

func missing(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

var _ = missing
