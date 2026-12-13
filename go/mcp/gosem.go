// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	tree_sitter "github.com/marcelocantos/sawmill/tscompat"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/lspclient"
	"github.com/marcelocantos/sawmill/model"
	"github.com/marcelocantos/sawmill/rewrite"
)

// Go verbs answer from gopls, the type checker's view of the code, rather
// than from identifier text. Name matching cannot tell backup.DefaultDir from
// endpoint.DefaultDir, cannot see s.DBPath() as a call to (*Store).DBPath,
// and cannot rename a package-level name together with its qualified uses.
// Every one of those faults (🎯T117) is the same missing piece: Go names
// resolve through packages and types. gopls resolves them; sawmill finds the
// declaration, asks gopls, and turns the answer into a preview.

// goDecl is a Go declaration that a symbol argument can name.
type goDecl struct {
	Name     string
	Kind     string // func, method, type, var, const, field
	Package  string // package clause name
	Receiver string // receiver or containing type, for methods and fields
	File     string // absolute path
	Line     int    // 1-based line of the name identifier
	Col      int    // 1-based byte column of the name identifier
	// InInterface marks a method declared in an interface type.
	InInterface bool
}

// Qualified returns the name as an agent would write it: pkg.Name, or
// pkg.Type.Name for methods and fields.
func (d goDecl) Qualified() string {
	if d.Receiver != "" {
		return d.Package + "." + d.Receiver + "." + d.Name
	}
	return d.Package + "." + d.Name
}

// isGoPath reports whether path is a Go source file.
func isGoPath(path string) bool { return strings.HasSuffix(path, ".go") }

// splitGoSymbol splits a possibly qualified Go name into qualifiers and the
// bare name: "backup.DefaultDir" → ([backup], DefaultDir); "(*Store).DBPath"
// → ([Store], DBPath); "store.Store.DBPath" → ([store Store], DBPath).
func splitGoSymbol(symbol string) ([]string, string) {
	s := strings.NewReplacer("(", "", ")", "", "*", "").Replace(symbol)
	parts := strings.Split(s, ".")
	return parts[:len(parts)-1], parts[len(parts)-1]
}

// matchesQualifiers reports whether d is named by quals. One qualifier may
// name the package (by clause name or directory suffix) or the receiver; two
// name the package and then the receiver.
func (d goDecl) matchesQualifiers(quals []string, root string) bool {
	pkgMatch := func(q string) bool {
		if q == d.Package {
			return true
		}
		rel, err := filepath.Rel(root, filepath.Dir(d.File))
		if err != nil {
			return false
		}
		rel = filepath.ToSlash(rel)
		return rel == q || strings.HasSuffix(rel, "/"+q)
	}
	switch len(quals) {
	case 0:
		return true
	case 1:
		return pkgMatch(quals[0]) || quals[0] == d.Receiver
	case 2:
		return pkgMatch(quals[0]) && quals[1] == d.Receiver
	}
	return false
}

// findGoDecls returns every owned Go declaration that symbol names, in files
// whose path contains pathFilter.
func findGoDecls(m *model.CodebaseModel, symbol, pathFilter string) ([]goDecl, error) {
	quals, name := splitGoSymbol(symbol)
	if name == "" {
		return nil, nil
	}
	records, err := m.Store.TrackedFilesWithMeta()
	if err != nil {
		return nil, err
	}
	goAdapter := adapters.ForExtension("go")
	var out []goDecl
	for _, rec := range records {
		if !isGoPath(rec.Path) || (pathFilter != "" && !strings.Contains(rec.Path, pathFilter)) {
			continue
		}
		source, err := os.ReadFile(rec.Path)
		if err != nil || !bytes.Contains(source, []byte(name)) {
			continue
		}
		if scope, _ := m.Store.FileScope(rec.Path); scope == "library" {
			continue
		}
		tree, err := forest.ParseSource(source, goAdapter)
		if err != nil || tree == nil {
			continue
		}
		for _, d := range goDeclsInFile(rec.Path, source, tree) {
			if d.Name == name && d.matchesQualifiers(quals, m.Root) {
				out = append(out, d)
			}
		}
		tree.Close()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

// goDeclsInFile lists the package-level declarations in one Go file, with
// methods, struct fields and interface methods attributed to their type.
func goDeclsInFile(path string, source []byte, tree *tree_sitter.Tree) []goDecl {
	root := tree.RootNode()
	text := func(n *tree_sitter.Node) string { return string(source[n.StartByte():n.EndByte()]) }
	pkg := ""
	var out []goDecl
	add := func(n *tree_sitter.Node, kind, recv string) {
		if n == nil {
			return
		}
		p := n.StartPosition()
		out = append(out, goDecl{
			Name: text(n), Kind: kind, Package: pkg, Receiver: recv,
			File: path, Line: int(p.Row) + 1, Col: int(p.Column) + 1,
		})
	}
	// namesOf yields every identifier child of n bound to the "name" field.
	namesOf := func(n *tree_sitter.Node, fn func(*tree_sitter.Node)) {
		for i := uint(0); i < n.NamedChildCount(); i++ {
			c := n.NamedChild(i)
			if c == nil {
				continue
			}
			switch c.Kind() {
			case "identifier", "field_identifier", "type_identifier":
				fn(c)
			}
		}
	}
	var typeMembers func(typeName string, t *tree_sitter.Node)
	typeMembers = func(typeName string, t *tree_sitter.Node) {
		if t == nil {
			return
		}
		switch t.Kind() {
		case "struct_type":
			for i := uint(0); i < t.NamedChildCount(); i++ {
				list := t.NamedChild(i)
				if list == nil || list.Kind() != "field_declaration_list" {
					continue
				}
				for j := uint(0); j < list.NamedChildCount(); j++ {
					f := list.NamedChild(j)
					if f != nil && f.Kind() == "field_declaration" {
						namesOf(f, func(n *tree_sitter.Node) {
							if n.Kind() == "field_identifier" {
								add(n, "field", typeName)
							}
						})
					}
				}
			}
		case "interface_type":
			for i := uint(0); i < t.NamedChildCount(); i++ {
				e := t.NamedChild(i)
				if e != nil && (e.Kind() == "method_elem" || e.Kind() == "method_spec") {
					add(e.ChildByFieldName("name"), "method", typeName)
					out[len(out)-1].InInterface = true
				}
			}
		}
	}
	var specs func(n *tree_sitter.Node, kind string)
	specs = func(n *tree_sitter.Node, kind string) {
		for i := uint(0); i < n.NamedChildCount(); i++ {
			c := n.NamedChild(i)
			if c == nil {
				continue
			}
			switch c.Kind() {
			case "const_spec", "var_spec":
				namesOf(c, func(id *tree_sitter.Node) {
					if id.Kind() == "identifier" {
						add(id, kind, "")
					}
				})
			case "var_spec_list", "const_spec_list":
				specs(c, kind)
			case "type_spec", "type_alias":
				nameNode := c.ChildByFieldName("name")
				add(nameNode, "type", "")
				if nameNode != nil {
					typeMembers(text(nameNode), c.ChildByFieldName("type"))
				}
			}
		}
	}
	for i := uint(0); i < root.NamedChildCount(); i++ {
		n := root.NamedChild(i)
		if n == nil {
			continue
		}
		switch n.Kind() {
		case "package_clause":
			for j := uint(0); j < n.NamedChildCount(); j++ {
				if c := n.NamedChild(j); c != nil && c.Kind() == "package_identifier" {
					pkg = text(c)
				}
			}
		case "function_declaration":
			add(n.ChildByFieldName("name"), "func", "")
		case "method_declaration":
			add(n.ChildByFieldName("name"), "method", goReceiverType(n.ChildByFieldName("receiver"), source))
		case "type_declaration":
			specs(n, "type")
		case "const_declaration":
			specs(n, "const")
		case "var_declaration":
			specs(n, "var")
		}
	}
	return out
}

// goReceiverType returns the base type name of a method receiver list, read
// from the syntax tree: "(s *Store)" → "Store", "(m *Map[K, V])" → "Map".
func goReceiverType(recv *tree_sitter.Node, source []byte) string {
	if recv == nil {
		return ""
	}
	var t *tree_sitter.Node
	for i := uint(0); i < recv.NamedChildCount(); i++ {
		if p := recv.NamedChild(i); p != nil && p.Kind() == "parameter_declaration" {
			t = p.ChildByFieldName("type")
			break
		}
	}
	for t != nil {
		switch t.Kind() {
		case "type_identifier":
			return string(source[t.StartByte():t.EndByte()])
		case "pointer_type", "parenthesized_type":
			t = t.NamedChild(0)
		case "generic_type":
			t = t.ChildByFieldName("type")
		default:
			return ""
		}
	}
	return ""
}

// goWorkspaceRoot returns the directory gopls should be started in for file:
// the nearest go.work above it, else the nearest go.mod, else the file's
// directory.
func goWorkspaceRoot(file string) string {
	dir := filepath.Dir(file)
	modDir := ""
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil && os.Getenv("GOWORK") != "off" {
			return d
		}
		if modDir == "" {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				modDir = d
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	if modDir != "" {
		return modDir
	}
	return dir
}

// goplsFor returns the gopls client serving file's workspace.
func goplsFor(m *model.CodebaseModel, file string) (*lspclient.Client, error) {
	if m.LSP == nil {
		return nil, fmt.Errorf("LSP pool not initialised")
	}
	c, err := m.LSP.GetErr(adapters.ForExtension("go"), goWorkspaceRoot(file))
	if err != nil {
		return nil, fmt.Errorf("%w (install with `go install golang.org/x/tools/gopls@latest`)", err)
	}
	return c, nil
}

// relPath returns path relative to root when it lies inside it.
func relPath(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// describeGoDecls lists candidates for an ambiguity refusal.
func describeGoDecls(root string, decls []goDecl) string {
	var sb strings.Builder
	for _, d := range decls {
		fmt.Fprintf(&sb, "  %s (%s) %s:%d:%d\n", d.Qualified(), d.Kind, relPath(root, d.File), d.Line, d.Col)
	}
	return sb.String()
}

// goReferences returns the unique reference sites of d, excluding the
// declaration itself, sorted by file and position.
func goReferences(m *model.CodebaseModel, d goDecl) ([]lspclient.Location, error) {
	c, err := goplsFor(m, d.File)
	if err != nil {
		return nil, err
	}
	locs, err := c.ReferencesOpts(context.Background(), d.File, uint32(d.Line), uint32(d.Col), false)
	if err != nil {
		return nil, err
	}
	seen := map[lspclient.Location]bool{}
	var out []lspclient.Location
	for _, l := range locs {
		if seen[l] || (l.File == d.File && int(l.Line) == d.Line && int(l.Column) == d.Col) {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Column < out[j].Column
	})
	return out, nil
}

// The edit invariant. Every Go edit is computed from some other view of the
// code: an anchor the agent typed, a parameter position, gopls's answer, the
// session's root. When that view and the bytes being edited disagree, the
// verb refuses instead of guessing. Concretely:
//   - an anchor must sit on an occurrence of the name being renamed;
//   - every range gopls asks to replace must hold the old name, in the bytes
//     gopls computed against (lspclient refuses a file that changed since);
//   - every reference must still be the name at the reported position;
//   - a parameter position must fall between parameters, not inside a
//     grouped declaration;
//   - bind and dispatch run as one step, so the root cannot move between them.

// expectIdent checks that src holds name at byte offset off as a whole
// identifier.
func expectIdent(src []byte, off uint, name string) bool {
	end := off + uint(len(name))
	if end > uint(len(src)) || string(src[off:end]) != name {
		return false
	}
	isIdent := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
	}
	return (off == 0 || !isIdent(src[off-1])) && (end == uint(len(src)) || !isIdent(src[end]))
}

// goRenameChanges asks gopls to rename the identifier oldName at
// file:line:col and returns the resulting file changes.
func goRenameChanges(m *model.CodebaseModel, file string, line, col int, oldName, to string) ([]forest.FileChange, error) {
	c, err := goplsFor(m, file)
	if err != nil {
		return nil, err
	}
	res, err := c.Rename(context.Background(), file, uint32(line), uint32(col), to)
	if err != nil {
		return nil, fmt.Errorf("gopls rename: %w", err)
	}
	paths := make([]string, 0, len(res.Edits))
	for p := range res.Edits {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var changes []forest.FileChange
	for _, p := range paths {
		src := res.Sources[p]
		var rs []rewrite.Edit
		for _, e := range res.Edits[p] {
			if e.End-e.Start != uint(len(oldName)) || !expectIdent(src, e.Start, oldName) {
				l, cc := lineColForOffset(src, e.Start)
				return nil, fmt.Errorf("gopls asked to replace text other than %q at %s:%d:%d; nothing renamed", oldName, relPath(m.Root, p), l, cc)
			}
			rs = append(rs, rewrite.Edit{Start: e.Start, End: e.End, Replacement: e.NewText})
		}
		newSrc := rewrite.ApplyEdits(src, rs)
		if !bytes.Equal(newSrc, src) {
			changes = append(changes, forest.FileChange{Path: p, Original: src, NewSource: newSrc})
		}
	}
	return changes, nil
}

// goNodeAt returns the smallest named node covering the 1-based line and
// byte column in source.
func goNodeAt(tree *tree_sitter.Tree, source []byte, line, col int) *tree_sitter.Node {
	off, ok := byteOffsetForLineCol(source, line, col)
	if !ok {
		return nil
	}
	return tree.RootNode().DescendantForByteRange(off, off+1)
}

// goIdentAt reports whether the syntax tree has an identifier spelled name
// starting at the 1-based line and byte column.
func goIdentAt(tree *tree_sitter.Tree, src []byte, line, col int, name string) bool {
	off, ok := byteOffsetForLineCol(src, line, col)
	if !ok {
		return false
	}
	n := tree.RootNode().DescendantForByteRange(off, off)
	if n == nil || n.StartByte() != off {
		return false
	}
	switch n.Kind() {
	case "identifier", "field_identifier", "type_identifier":
		return string(src[n.StartByte():n.EndByte()]) == name
	}
	return false
}

// goParamSlot is one logical parameter: a name in a parameter declaration,
// or a whole unnamed declaration.
type goParamSlot struct {
	decl        *tree_sitter.Node
	firstInDecl bool
}

// goParamSlots lists the logical parameters of a Go parameter list:
// `(a, b int, c string)` has three, the first two sharing one declaration.
// named is false when the list uses unnamed parameters, which cannot be
// mixed with a named one.
func goParamSlots(params *tree_sitter.Node) (slots []goParamSlot, named bool, variadic bool) {
	named = true
	for i := uint(0); i < params.NamedChildCount(); i++ {
		p := params.NamedChild(i)
		if p == nil {
			continue
		}
		switch p.Kind() {
		case "parameter_declaration", "variadic_parameter_declaration":
		default:
			continue // comments
		}
		if p.Kind() == "variadic_parameter_declaration" {
			variadic = true
		}
		names := 0
		for j := uint(0); j < p.NamedChildCount(); j++ {
			if c := p.NamedChild(j); c != nil && c.Kind() == "identifier" {
				names++
			}
		}
		if names == 0 {
			named = false
			names = 1
		}
		for k := 0; k < names; k++ {
			slots = append(slots, goParamSlot{decl: p, firstInDecl: k == 0})
		}
	}
	return slots, named, variadic
}

// goSlotIndex turns a position argument into a 0-based logical index in a
// list of n items: "" or "last" is n, "first" is 0, "k" is k-1 (clamped to n).
func goSlotIndex(position string, n int) (int, error) {
	switch position {
	case "", "last":
		return n, nil
	case "first":
		return 0, nil
	}
	k, err := strconv.Atoi(position)
	if err != nil || k < 1 {
		return 0, fmt.Errorf("invalid position %q: must be first, last, or a positive integer", position)
	}
	if k-1 > n {
		return n, nil
	}
	return k - 1, nil
}

// goListInsert returns the edit inserting text before item idx of a
// parenthesised list whose items are given (idx == len(items) appends).
// Positions come from the list's own tokens, never from scanning its text:
// a comma inside a trailing comment is not a separator.
func goListInsert(list *tree_sitter.Node, items []*tree_sitter.Node, idx int, text string) (rewrite.Edit, error) {
	if idx < len(items) {
		at := items[idx].StartByte()
		return rewrite.Edit{Start: at, End: at, Replacement: text + ", "}, nil
	}
	var open, trailingComma *tree_sitter.Node
	var lastEnd uint
	if len(items) > 0 {
		lastEnd = items[len(items)-1].EndByte()
	}
	for i := uint(0); i < list.ChildCount(); i++ {
		c := list.Child(i)
		if c == nil {
			continue
		}
		switch c.Kind() {
		case "(":
			open = c
		case ",":
			if len(items) > 0 && c.StartByte() >= lastEnd {
				trailingComma = c
			}
		}
	}
	switch {
	case trailingComma != nil:
		at := trailingComma.EndByte()
		return rewrite.Edit{Start: at, End: at, Replacement: " " + text + ","}, nil
	case len(items) > 0:
		return rewrite.Edit{Start: lastEnd, End: lastEnd, Replacement: ", " + text}, nil
	case open != nil:
		return rewrite.Edit{Start: open.EndByte(), End: open.EndByte(), Replacement: text}, nil
	}
	return rewrite.Edit{}, fmt.Errorf("list at byte %d has no opening parenthesis", list.StartByte())
}

// goOperandIsType reports whether the operand of a selector call names a
// type, which makes the call a method expression (T.M(recv, args...)). It
// asks gopls where the operand's base identifier is defined: a type or alias
// declaration means a type, whatever the spelling (*T, pkg.T, List[int], an
// alias). An operand sawmill cannot resolve is an error, not a guess.
func goOperandIsType(c *lspclient.Client, file string, src []byte, operand *tree_sitter.Node) (bool, error) {
	n := operand
	for n != nil {
		switch n.Kind() {
		case "identifier", "type_identifier", "field_identifier":
			goto resolved
		case "parenthesized_expression", "parenthesized_type", "pointer_type":
			n = n.NamedChild(0)
		case "unary_expression":
			n = n.ChildByFieldName("operand")
		case "index_expression", "type_instantiation_expression":
			n = n.ChildByFieldName("operand")
			if n == nil {
				n = operand.NamedChild(0)
			}
		case "generic_type":
			n = n.ChildByFieldName("type")
		case "selector_expression":
			n = n.ChildByFieldName("field")
		case "qualified_type":
			n = n.ChildByFieldName("name")
		default:
			// A call result, a literal: a value.
			return false, nil
		}
	}
	return false, fmt.Errorf("cannot read the operand at byte %d", operand.StartByte())
resolved:
	p := n.StartPosition()
	locs, err := c.Definition(context.Background(), file, uint32(p.Row)+1, uint32(p.Column)+1)
	if err != nil {
		return false, err
	}
	if len(locs) == 0 {
		return false, fmt.Errorf("gopls has no definition for %q", string(src[n.StartByte():n.EndByte()]))
	}
	def := locs[0]
	dsrc, err := os.ReadFile(def.File)
	if err != nil {
		return false, err
	}
	tree, err := forest.ParseSource(dsrc, adapters.ForExtension("go"))
	if err != nil || tree == nil {
		return false, fmt.Errorf("parsing %s: %v", def.File, err)
	}
	defer tree.Close()
	dn := goNodeAt(tree, dsrc, int(def.Line), int(def.Column))
	if dn == nil || dn.Parent() == nil {
		return false, nil
	}
	switch dn.Parent().Kind() {
	case "type_spec", "type_alias":
		name := dn.Parent().ChildByFieldName("name")
		return name != nil && name.StartByte() == dn.StartByte(), nil
	}
	return false, nil
}

// goAddParameterChanges adds a parameter to the Go function or method d and
// passes arg at every call site gopls reports. References that are not calls
// (a function value, a method value) cannot take an argument; they are
// returned so the caller can name them instead of leaving them silently
// broken.
func goAddParameterChanges(m *model.CodebaseModel, d goDecl, paramName, paramType, arg, position string) (changes []forest.FileChange, calls int, notCalls []string, err error) {
	if d.InInterface {
		return nil, 0, nil, fmt.Errorf("%s is an interface method; changing it means changing every implementation, which add_parameter does not do. Change the interface and its implementations by hand, or use rename", d.Qualified())
	}
	c, err := goplsFor(m, d.File)
	if err != nil {
		return nil, 0, nil, err
	}
	if d.Kind == "method" {
		impls, err := c.Implementation(context.Background(), d.File, uint32(d.Line), uint32(d.Col))
		if err != nil {
			return nil, 0, nil, fmt.Errorf("gopls implementation: %w", err)
		}
		if len(impls) > 0 {
			var where []string
			for _, l := range impls {
				where = append(where, fmt.Sprintf("%s:%d", relPath(m.Root, l.File), l.Line))
			}
			return nil, 0, nil, fmt.Errorf("%s satisfies an interface method (%s); a new parameter would break that. Nothing changed", d.Qualified(), strings.Join(where, ", "))
		}
	}
	refs, err := goReferences(m, d)
	if err != nil {
		return nil, 0, nil, err
	}
	goAdapter := adapters.ForExtension("go")

	type fileEdits struct {
		src   []byte
		tree  *tree_sitter.Tree
		edits []rewrite.Edit
	}
	files := map[string]*fileEdits{}
	load := func(path string) (*fileEdits, error) {
		if f, ok := files[path]; ok {
			return f, nil
		}
		src, err := c.ReadUnchanged(path)
		if err != nil {
			return nil, err
		}
		tree, err := forest.ParseSource(src, goAdapter)
		if err != nil || tree == nil {
			return nil, fmt.Errorf("parsing %s: %v", path, err)
		}
		f := &fileEdits{src: src, tree: tree}
		files[path] = f
		return f, nil
	}
	defer func() {
		for _, f := range files {
			f.tree.Close()
		}
	}()

	// Declaration: insert "name type" into the parameter list.
	df, err := load(d.File)
	if err != nil {
		return nil, 0, nil, err
	}
	if !goIdentAt(df.tree, df.src, d.Line, d.Col, d.Name) {
		return nil, 0, nil, fmt.Errorf("%s is no longer at %s:%d:%d; retry", d.Qualified(), relPath(m.Root, d.File), d.Line, d.Col)
	}
	nameNode := goNodeAt(df.tree, df.src, d.Line, d.Col)
	var fn *tree_sitter.Node
	for n := nameNode; n != nil; n = n.Parent() {
		if n.Kind() == "function_declaration" || n.Kind() == "method_declaration" {
			fn = n
			break
		}
	}
	if fn == nil {
		return nil, 0, nil, fmt.Errorf("%s is not a function or method declaration", d.Qualified())
	}
	params := fn.ChildByFieldName("parameters")
	if params == nil {
		return nil, 0, nil, fmt.Errorf("%s has no parameter list", d.Qualified())
	}
	slots, named, variadic := goParamSlots(params)
	if !named {
		return nil, 0, nil, fmt.Errorf("%s has unnamed parameters; Go cannot mix named and unnamed ones, so a named parameter cannot be added", d.Qualified())
	}
	idx, err := goSlotIndex(position, len(slots))
	if err != nil {
		return nil, 0, nil, err
	}
	if variadic && idx == len(slots) {
		return nil, 0, nil, fmt.Errorf("%s ends in a variadic parameter; a parameter can only be added before it (position=\"first\" or a number)", d.Qualified())
	}
	if idx < len(slots) && !slots[idx].firstInDecl {
		return nil, 0, nil, fmt.Errorf("position %s falls inside the grouped declaration %q of %s; inserting there would change its neighbours' types. Pick a position at a declaration boundary", position, string(df.src[slots[idx].decl.StartByte():slots[idx].decl.EndByte()]), d.Qualified())
	}
	var declItems []*tree_sitter.Node
	for _, sl := range slots {
		if sl.firstInDecl {
			declItems = append(declItems, sl.decl)
		}
	}
	declIdx := 0
	for i := 0; i < idx; i++ {
		if slots[i].firstInDecl {
			declIdx++
		}
	}
	declEdit, err := goListInsert(params, declItems, declIdx, paramName+" "+paramType)
	if err != nil {
		return nil, 0, nil, err
	}
	df.edits = append(df.edits, declEdit)

	// Call sites.
	for _, r := range refs {
		f, err := load(r.File)
		if err != nil {
			return nil, 0, nil, err
		}
		site := fmt.Sprintf("%s:%d:%d", relPath(m.Root, r.File), r.Line, r.Column)
		if !goIdentAt(f.tree, f.src, int(r.Line), int(r.Column), d.Name) {
			return nil, 0, nil, fmt.Errorf("gopls reported %s at %s, but the file holds something else there; nothing changed", d.Name, site)
		}
		id := goNodeAt(f.tree, f.src, int(r.Line), int(r.Column))
		callee := id
		methodExpr := false
		if callee != nil && callee.Parent() != nil && callee.Parent().Kind() == "selector_expression" {
			callee = callee.Parent()
			// A method expression, T.M(recv, args) or (*T).M(recv, args),
			// passes the receiver as its first argument. Whether the operand
			// is a type is gopls's call, not the spelling's.
			if d.Kind == "method" {
				if operand := callee.ChildByFieldName("operand"); operand != nil {
					isType, err := goOperandIsType(c, r.File, f.src, operand)
					if err != nil {
						return nil, 0, nil, fmt.Errorf("cannot tell whether the call at %s is a method expression (%v); nothing changed", site, err)
					}
					methodExpr = isType
				}
			}
		}
		var call *tree_sitter.Node
		if callee != nil && callee.Parent() != nil && callee.Parent().Kind() == "call_expression" {
			fnField := callee.Parent().ChildByFieldName("function")
			if fnField != nil && fnField.StartByte() == callee.StartByte() && fnField.EndByte() == callee.EndByte() {
				call = callee.Parent()
			}
		}
		if call == nil {
			notCalls = append(notCalls, site)
			continue
		}
		args := call.ChildByFieldName("arguments")
		if args == nil {
			notCalls = append(notCalls, site)
			continue
		}
		var items []*tree_sitter.Node
		spread := false
		for i := uint(0); i < args.NamedChildCount(); i++ {
			a := args.NamedChild(i)
			if a == nil || a.Kind() == "comment" {
				continue
			}
			if a.Kind() == "variadic_argument" {
				spread = true
			}
			items = append(items, a)
		}
		want := len(slots)
		ai := idx
		if methodExpr {
			want++
			ai++
		}
		mismatch := len(items) != want || spread
		if variadic {
			// The new argument goes before the variadic part, so any number
			// of trailing arguments (or a spread) is fine.
			mismatch = len(items) < want-1
		}
		if mismatch {
			return nil, 0, nil, fmt.Errorf("the call at %s passes %d argument(s) where %s takes %d; it may pass a multi-value call or a spread, and sawmill cannot place the new argument. Nothing changed", site, len(items), d.Qualified(), want)
		}
		if methodExpr && ai < 1 {
			return nil, 0, nil, fmt.Errorf("the method expression at %s would take the new argument before its receiver; nothing changed", site)
		}
		callEdit, err := goListInsert(args, items, ai, arg)
		if err != nil {
			return nil, 0, nil, err
		}
		f.edits = append(f.edits, callEdit)
		calls++
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		f := files[p]
		if len(f.edits) == 0 {
			continue
		}
		changes = append(changes, forest.FileChange{Path: p, Original: f.src, NewSource: rewrite.ApplyEdits(f.src, f.edits)})
	}
	return changes, calls, notCalls, nil
}
