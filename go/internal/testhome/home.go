// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package testhome isolates every test binary that loads persistent models.
package testhome

import (
	"os"
	"testing"
)

func Run(m *testing.M) {
	// The child daemon must use the same disposable home as its client.
	if os.Getenv("SAWMILL_TEST_CHILD_ADDR") != "" {
		m.Run()
		return
	}
	home, err := os.MkdirTemp("", "sawmill-test-home-*")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(home); err != nil {
			panic(err)
		}
	}()
	for _, key := range []string{"HOME", "USERPROFILE"} {
		if err := os.Setenv(key, home); err != nil {
			panic(err)
		}
	}
	m.Run()
}
