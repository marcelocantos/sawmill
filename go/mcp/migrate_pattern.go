// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	tree_sitter "github.com/marcelocantos/sawmill/tscompat"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/rewrite"
)

// handleMigratePattern implements the migrate_pattern MCP tool (🎯T8.3) —
// generalised structural rewriting with explicit add/drop import semantics.
//
// Differences from apply_equivalence:
//   - One-shot: take old → new (no bidirectional pair); no need to teach a
//     persistent equivalence first.
//   - Optional add_import is added to every file that was actually rewritten.
//   - Optional drop_import is removed from each rewritten file iff the
//     import's symbol is no longer referenced anywhere else in the file.
func (h *Handler) handleMigratePattern(args map[string]any) (string, bool, error) {
	oldPatternStr, err := requireString(args, "old_pattern")
	if err != nil {
		return err.Error(), true, nil
	}
	newPatternStr, err := requireString(args, "new_pattern")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	addImports := stringList(args, "add_import")
	dropImport := optString(args, "drop_import")
	format := optBool(args, "format")

	if oldPatternStr == newPatternStr {
		return "old_pattern and new_pattern must differ", true, nil
	}

	srcPat := ParsePattern(oldPatternStr)

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	var changes []forest.FileChange
	var diffs []string
	totalRewrites := 0
	importsAdded := 0
	importsDropped := 0

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			adapter := acc.Adapter()
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: source,
				Tree:           tree,
				Adapter:        adapter,
			}

			matches := findEquivalenceMatches(pf, srcPat, newPatternStr)
			if len(matches) == 0 {
				return nil
			}

			edits := equivalenceEdits(matches)
			newSource := rewrite.ApplyEdits(source, edits)
			if string(newSource) == string(source) {
				return nil
			}

			added := false
			dropped := false

			if isGoPath(acc.Path()) {
				// Go: real import-block edits, and goimports's clean-up of
				// imports the rewrite left unused (os after os.IsNotExist
				// goes, for one).
				before := goImportCount(newSource)
				if dropImport != "" {
					if updated, didDrop := dropImportFromSourceIfUnused(newSource, adapter, dropImport); didDrop {
						newSource = updated
					}
				}
				fixed, n, ferr := rewrite.GoFixImports(acc.Path(), newSource, addImports)
				if ferr != nil {
					return fmt.Errorf("rewrite left %s unparseable: %w", relPath(m.Root, acc.Path()), ferr)
				}
				newSource = fixed
				added = n > 0
				dropped = goImportCount(newSource) < before+n
			} else {
				for _, imp := range addImports {
					if updated, didAdd := addImportToSource(newSource, adapter, imp); didAdd {
						newSource = updated
						added = true
					}
				}
				if dropImport != "" {
					if updated, didDrop := dropImportFromSourceIfUnused(newSource, adapter, dropImport); didDrop {
						newSource = updated
						dropped = true
					}
				}
			}

			if format {
				newSource, _ = rewrite.FormatSource(adapter, newSource)
			}

			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			totalRewrites += len(matches)
			if added {
				importsAdded++
			}
			if dropped {
				importsDropped++
			}
			return nil
		})
		if err != nil {
			return fmt.Sprintf("processing %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return "Pattern not found in scope.", false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Migrated pattern in %d file(s) (%d rewrite(s); imports added in %d, dropped in %d). Call apply to write.\n\n",
		len(changes), totalRewrites, importsAdded, importsDropped)
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// stringList reads an argument that may be a JSON array of strings or a
// single string holding a comma-separated list.
func stringList(args map[string]any, key string) []string {
	var out []string
	switch v := args[key].(type) {
	case string:
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		out = append(out, v...)
	}
	return out
}

// goImportCount counts import specs in Go source, cheaply: quoted paths
// inside import declarations.
func goImportCount(src []byte) int {
	n := 0
	inBlock := false
	for _, line := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "import ("):
			inBlock = true
		case inBlock && t == ")":
			inBlock = false
		case inBlock && strings.Contains(t, "\""):
			n++
		case strings.HasPrefix(t, "import ") && strings.Contains(t, "\""):
			n++
		}
	}
	return n
}

// addImportToSource splices an import line into source after the file's
// preamble (package + existing imports), if not already present. Returns
// (new_source, added).
func addImportToSource(source []byte, adapter adapters.LanguageAdapter, importPath string) ([]byte, bool) {
	if adapter != nil && adapter.LSPLanguageID() == "go" {
		out, n, err := rewrite.GoFixImports("source.go", source, []string{importPath})
		if err != nil || n == 0 {
			return source, false
		}
		return out, true
	}
	importLine := adapter.GenImport(importPath)
	if bytes.Contains(source, []byte(importLine)) {
		return source, false
	}
	pos := findImportInsertionPos(source, adapter)
	out := make([]byte, 0, len(source)+len(importLine))
	out = append(out, source[:pos]...)
	out = append(out, importLine...)
	out = append(out, source[pos:]...)
	return out, true
}

// dropImportFromSourceIfUnused removes the import line if its referenced
// symbol no longer appears elsewhere in the file. Returns
// (new_source, dropped). The "symbol" is the trailing path component of
// importPath — sufficient for the common case (e.g. "fmt" → look for "fmt.")
// without parsing per-language import grammars.
func dropImportFromSourceIfUnused(source []byte, adapter adapters.LanguageAdapter, importPath string) ([]byte, bool) {
	importLine := adapter.GenImport(importPath)
	idx := bytes.Index(source, []byte(importLine))
	if idx < 0 {
		return source, false
	}
	// Source with the import line excised — used for the "still referenced?" check.
	without := make([]byte, 0, len(source)-len(importLine))
	without = append(without, source[:idx]...)
	without = append(without, source[idx+len(importLine):]...)

	symbol := lastImportPathComponent(importPath)
	if symbol != "" && containsIdentifierToken(without, symbol) {
		return source, false
	}
	return without, true
}

// findImportInsertionPos returns the byte offset at which to insert a new
// import line: the start of the file. Go files never come here; they take
// rewrite.GoFixImports, which edits the import block itself.
func findImportInsertionPos(source []byte, adapter adapters.LanguageAdapter) uint {
	return 0
}

// lastImportPathComponent returns the trailing identifier component of an
// import path (e.g. "encoding/json" → "json", "std::env" → "env",
// "react" → "react"). Heuristic, supports the common path separators.
func lastImportPathComponent(importPath string) string {
	for _, sep := range []string{"::", "/", ".", "\\"} {
		if i := strings.LastIndex(importPath, sep); i >= 0 {
			return importPath[i+len(sep):]
		}
	}
	return importPath
}

// containsIdentifierToken reports whether token appears in source as a
// complete identifier (bounded by non-identifier characters). A weaker
// form of grepping that avoids matching inside other words.
var identTokenCache = map[string]*regexp.Regexp{}

func containsIdentifierToken(source []byte, token string) bool {
	re, ok := identTokenCache[token]
	if !ok {
		re = regexp.MustCompile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(token) + `($|[^A-Za-z0-9_])`)
		identTokenCache[token] = re
	}
	return re.Match(source)
}
