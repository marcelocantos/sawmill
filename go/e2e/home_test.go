// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"os"
	"testing"

	"github.com/marcelocantos/sawmill/internal/testhome"
)

// These suites drive tools outside the default core set (transform,
// find_symbol, central_symbols), so they serve the full surface.
func TestMain(m *testing.M) {
	_ = os.Setenv("SAWMILL_TOOLS", "all")
	// The shutdown test's child uses the disposable home of its parent so
	// the parent can verify that the child's stores were closed on disk.
	if os.Getenv("SAWMILL_TEST_CHILD_ADDR") != "" {
		m.Run()
		return
	}
	testhome.Run(m)
}
