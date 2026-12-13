// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"path/filepath"
	"strings"

	tree_sitter "github.com/marcelocantos/sawmill/tscompat"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
)

// Apply refuses a change that leaves a file with a syntax error it did not
// have before (🎯T117.5). Whichever verb produced the change — a rename, a
// signature edit, an import insertion, a user's codegen program — the check
// is the same, so "sawmill wrote code that does not parse" cannot reach disk.

// syntaxError locates one ERROR or MISSING node.
type syntaxError struct {
	line, col int
	missing   bool
}

// syntaxErrors returns every ERROR or MISSING node in source, parsed with
// adapter's grammar. ok is false when the file could not be parsed at all.
func syntaxErrors(source []byte, adapter adapters.LanguageAdapter) (errs []syntaxError, ok bool) {
	tree, err := forest.ParseSource(source, adapter)
	if err != nil || tree == nil {
		return nil, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if !root.HasError() {
		return nil, true
	}
	var walk func(n *tree_sitter.Node)
	walk = func(n *tree_sitter.Node) {
		if n == nil {
			return
		}
		if n.IsMissing() || n.Kind() == "ERROR" {
			p := n.StartPosition()
			errs = append(errs, syntaxError{line: int(p.Row) + 1, col: int(p.Column) + 1, missing: n.IsMissing()})
		}
		if !n.HasError() {
			return
		}
		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(root)
	return errs, true
}

// parseGate checks every pending change and returns a refusal naming each
// file that gains syntax errors, or "" when all of them parse at least as
// well as before.
func parseGate(root string, changes []forest.FileChange) string {
	var bad []string
	for _, c := range changes {
		ext := strings.TrimPrefix(filepath.Ext(c.Path), ".")
		adapter := adapters.ForExtension(ext)
		if adapter == nil || !forest.ShouldParse(c.NewSource) {
			continue
		}
		after, ok := syntaxErrors(c.NewSource, adapter)
		if !ok || len(after) == 0 {
			continue
		}
		before := 0
		if c.Original != nil {
			b, _ := syntaxErrors(c.Original, adapter)
			before = len(b)
		}
		if len(after) <= before {
			continue
		}
		e := after[0]
		what := "syntax error"
		if e.missing {
			what = "missing token"
		}
		bad = append(bad, fmt.Sprintf("  %s:%d:%d: %s (%d error(s) after, %d before)", relPath(root, c.Path), e.line, e.col, what, len(after), before))
	}
	if len(bad) == 0 {
		return ""
	}
	return fmt.Sprintf("Refusing to apply: the pending change leaves %d file(s) unparseable. Nothing was written.\n%s\n", len(bad), strings.Join(bad, "\n"))
}
