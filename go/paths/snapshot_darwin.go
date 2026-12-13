// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import "golang.org/x/sys/unix"

// clonefile shares data blocks until a write. The snapshot and the original
// are on the same volume and a failed clone leaves the store untouched.
func snapshotFile(src, dst string) error { return unix.Clonefile(src, dst, 0) }
