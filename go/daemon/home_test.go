// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"os"
	"testing"

	"github.com/marcelocantos/sawmill/internal/testhome"
)

// These suites drive tools outside the default core set (transform,
// find_symbol, central_symbols), so they serve the full surface.
func TestMain(m *testing.M) {
	_ = os.Setenv("SAWMILL_TOOLS", "all")
	testhome.Run(m)
}
