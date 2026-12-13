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

// errorKey identifies a syntax error by the text of its line, which survives
// the line moving: an edit elsewhere in the file shifts line numbers but not
// the broken line's content.
func errorKey(src []byte, e syntaxError) string {
	lines := strings.Split(string(src), "\n")
	if e.line-1 < len(lines) {
		return strings.TrimSpace(lines[e.line-1])
	}
	return ""
}

// parseGate checks every pending change. It returns a refusal naming each
// file that gains a syntax error (an error on a line that had none before),
// and notes for files it could not check, so a skip is visible rather than
// silent.
func parseGate(root string, changes []forest.FileChange) (refusal string, notes []string) {
	var bad []string
	for _, c := range changes {
		ext := strings.TrimPrefix(filepath.Ext(c.Path), ".")
		adapter := adapters.ForExtension(ext)
		if adapter == nil {
			continue // not a language sawmill parses
		}
		rel := relPath(root, c.Path)
		if !forest.ShouldParse(c.NewSource) {
			notes = append(notes, fmt.Sprintf("%s: not syntax-checked (too large or minified to parse)", rel))
			continue
		}
		after, ok := syntaxErrors(c.NewSource, adapter)
		if !ok {
			bad = append(bad, fmt.Sprintf("  %s: the new content does not parse at all", rel))
			continue
		}
		if len(after) == 0 {
			continue
		}
		before := map[string]int{}
		if c.Original != nil {
			if b, ok := syntaxErrors(c.Original, adapter); ok {
				for _, e := range b {
					before[errorKey(c.Original, e)]++
				}
			}
		}
		var fresh []syntaxError
		for _, e := range after {
			k := errorKey(c.NewSource, e)
			if before[k] > 0 {
				before[k]--
				continue
			}
			fresh = append(fresh, e)
		}
		if len(fresh) == 0 {
			continue
		}
		e := fresh[0]
		what := "syntax error"
		if e.missing {
			what = "missing token"
		}
		bad = append(bad, fmt.Sprintf("  %s:%d:%d: %s (%d new)", rel, e.line, e.col, what, len(fresh)))
	}
	if len(bad) == 0 {
		return "", notes
	}
	return fmt.Sprintf("Refusing to apply: the pending change leaves %d file(s) with new syntax errors. Nothing was written.\n%s\n", len(bad), strings.Join(bad, "\n")), notes
}
