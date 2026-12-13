//go:build !darwin && !linux

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import (
	"errors"
	"os"
)

func HoldStore(dir string) (*os.File, error) { return nil, os.MkdirAll(dir, 0755) }
func PruneStores(dry bool) error {
	return errors.New("store pruning requires macOS or Linux directory locks")
}
