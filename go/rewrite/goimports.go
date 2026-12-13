// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rewrite

import (
	"bytes"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/imports"
)

// GoFixImports adds each of paths to a Go file's imports and then does what
// goimports does: drop imports nothing uses any more, add standard imports a
// rewrite started using, and sort the block. Text insertion cannot do this
// safely: the first line of a file may be a licence comment, not the package
// clause, and an import written above `package` breaks the file.
//
// filename places the file in its module, so goimports resolves local
// packages. It returns src unchanged, and an error, if src does not parse.
func GoFixImports(filename string, src []byte, paths []string) ([]byte, int, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return src, 0, fmt.Errorf("parsing %s: %w", filename, err)
	}
	added := 0
	for _, p := range paths {
		if p == "" {
			continue
		}
		if astutil.AddImport(fset, f, p) {
			added++
		}
	}
	out := src
	if added > 0 {
		var buf bytes.Buffer
		if err := format.Node(&buf, fset, f); err != nil {
			return src, 0, fmt.Errorf("formatting %s: %w", filename, err)
		}
		out = buf.Bytes()
	}
	fixed, err := imports.Process(filename, out, &imports.Options{
		Comments:  true,
		TabIndent: true,
		TabWidth:  8,
	})
	if err != nil {
		return out, added, nil
	}
	return fixed, added, nil
}
