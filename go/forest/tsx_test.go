// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package forest

import (
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/adapters"
	tree_sitter "github.com/marcelocantos/sawmill/tscompat"
)

// TestTSXExtensionParsesJSX fails when .tsx is parsed with the TypeScript
// grammar: that grammar has no JSX, so <section/> is an error node and no
// jsx_* node appears. The TSX grammar accepts the same source.
func TestTSXExtensionParsesJSX(t *testing.T) {
	src := []byte("export const View = () => <section id=\"a\" />;\n")
	tree, err := ParseSourceWithTimeout(src, adapters.ForExtension("tsx"), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	root := tree.RootNode()
	if root == nil {
		t.Fatal("nil root")
	}
	if root.HasError() {
		t.Fatal("tsx JSX parsed with errors")
	}
	if !nodeHasKindPrefix(root, "jsx_") {
		t.Fatal("tsx parse produced no JSX node")
	}
}

// TestTypeScriptExtensionParsesTypeAssertion keeps .ts on the TypeScript
// grammar. `<number>1` is a type assertion there; the TSX grammar reads the
// same tokens as JSX.
func TestTypeScriptExtensionParsesTypeAssertion(t *testing.T) {
	src := []byte("const n = <number>1;\n")
	tree, err := ParseSourceWithTimeout(src, adapters.ForExtension("ts"), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	root := tree.RootNode()
	if root == nil {
		t.Fatal("nil root")
	}
	if root.HasError() {
		t.Fatal("typescript type assertion parsed with errors")
	}
	if nodeHasKindPrefix(root, "jsx_") {
		t.Fatal(".ts parsed as JSX")
	}
}

func nodeHasKindPrefix(n *tree_sitter.Node, prefix string) bool {
	if n == nil {
		return false
	}
	if strings.HasPrefix(n.Kind(), prefix) {
		return true
	}
	for i := uint(0); i < n.ChildCount(); i++ {
		if nodeHasKindPrefix(n.Child(i), prefix) {
			return true
		}
	}
	return false
}
