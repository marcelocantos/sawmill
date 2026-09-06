// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package forest_test

import (
	"errors"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
)

const reuseGoSource = `package p

func Add(a, b int) int { return a + b }
`

// parseGoRootKind parses reuseGoSource and returns the root node kind.
func parseGoRootKind(t *testing.T) string {
	t.Helper()
	tree, err := forest.ParseSource([]byte(reuseGoSource), adapters.ForExtension("go"))
	if err != nil {
		t.Fatalf("ParseSource: %v", err)
	}
	if tree == nil {
		t.Fatal("tree is nil")
	}
	defer tree.Release()
	if tree.RootNode().HasError() {
		t.Fatal("ordinary source parsed with errors")
	}
	return tree.RootNode().Kind()
}

// TestParserPoolSurvivesTimedOutParse pins the pool's contract: parsers are
// reused across parses, and a parser whose parse was abandoned at the
// deadline never serves a later parse. Both properties are exercised
// through the shipped path (ParseSource), which is where the pool lives.
func TestParserPoolSurvivesTimedOutParse(t *testing.T) {
	forest.ResetQuarantine()
	t.Cleanup(forest.ResetQuarantine)

	// Warm the pool and pin the expected shape before any timeout.
	want := parseGoRootKind(t)
	if want != "source_file" {
		t.Fatalf("root kind = %q, want source_file", want)
	}

	const budget = 100 * time.Millisecond
	_, err := forest.ParseSourceWithTimeout(pathologicalC(500), adapters.ForExtension("c"), budget)
	if !errors.Is(err, forest.ErrParseTimeout) {
		t.Fatalf("err = %v, want ErrParseTimeout", err)
	}

	// Several parses in a row so that whichever parser the pool hands back
	// is exercised; a parser poisoned by the abandoned parse would surface
	// as an error-bearing or empty tree.
	for i := 0; i < 4; i++ {
		if got := parseGoRootKind(t); got != want {
			t.Fatalf("parse %d after timeout: root kind = %q, want %q", i, got, want)
		}
	}
}

// TestReleasedTreeIsInert pins the wrapper's Release contract: a released
// tree answers nil rather than another parse's nodes.
func TestReleasedTreeIsInert(t *testing.T) {
	tree, err := forest.ParseSource([]byte(reuseGoSource), adapters.ForExtension("go"))
	if err != nil {
		t.Fatalf("ParseSource: %v", err)
	}
	tree.Release()
	if tree.RootNode() != nil {
		t.Fatal("RootNode after Release is non-nil")
	}
	tree.Release() // idempotent
}
