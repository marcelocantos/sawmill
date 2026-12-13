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

// goReceiverType returns the base type name of a method receiver list:
// "(s *Store)" → "Store", "(l List[T])" → "List".
func goReceiverType(recv *tree_sitter.Node, source []byte) string {
	if recv == nil {
		return ""
	}
	s := string(source[recv.StartByte():recv.EndByte()])
	s = strings.Trim(s, "()")
	if i := strings.LastIndexAny(s, " \t*"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexByte(s, '['); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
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

// goRenameChanges asks gopls to rename the identifier at file:line:col and
// returns the resulting file changes.
func goRenameChanges(m *model.CodebaseModel, file string, line, col int, to string) ([]forest.FileChange, error) {
	c, err := goplsFor(m, file)
	if err != nil {
		return nil, err
	}
	edits, err := c.Rename(context.Background(), file, uint32(line), uint32(col), to)
	if err != nil {
		return nil, fmt.Errorf("gopls rename: %w", err)
	}
	return applyTextEdits(edits)
}

// applyTextEdits turns per-file byte edits into file changes, in path order.
func applyTextEdits(edits map[string][]lspclient.TextEdit) ([]forest.FileChange, error) {
	paths := make([]string, 0, len(edits))
	for p := range edits {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var changes []forest.FileChange
	for _, p := range paths {
		src, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", p, err)
		}
		var rs []rewrite.Edit
		for _, e := range edits[p] {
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

// goAddParameterChanges adds a parameter to the Go function or method d and
// passes arg at every call site gopls reports. References that are not calls
// (a function value, a method expression) cannot take an argument; they are
// returned so the caller can name them instead of leaving them silently
// broken.
func goAddParameterChanges(m *model.CodebaseModel, d goDecl, paramName, paramType, arg, position string) (changes []forest.FileChange, calls int, notCalls []string, err error) {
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
		src, err := os.ReadFile(path)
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
	for i := uint(0); i < params.NamedChildCount(); i++ {
		if p := params.NamedChild(i); p != nil && p.Kind() == "variadic_parameter_declaration" && position != "first" && position != "1" {
			return nil, 0, nil, fmt.Errorf("%s ends in a variadic parameter; a parameter can only be added before it (position=\"first\" or a number)", d.Qualified())
		}
	}
	paramText := paramName + " " + paramType
	off, prefix, suffix, err := resolveParamPosition(df.src, params, paramText, position)
	if err != nil {
		return nil, 0, nil, err
	}
	df.edits = append(df.edits, rewrite.Edit{Start: off, End: off, Replacement: prefix + paramText + suffix})

	// Call sites.
	for _, r := range refs {
		f, err := load(r.File)
		if err != nil {
			return nil, 0, nil, err
		}
		id := goNodeAt(f.tree, f.src, int(r.Line), int(r.Column))
		callee := id
		if callee != nil && callee.Parent() != nil && callee.Parent().Kind() == "selector_expression" {
			callee = callee.Parent()
		}
		var call *tree_sitter.Node
		if callee != nil && callee.Parent() != nil && callee.Parent().Kind() == "call_expression" {
			fnField := callee.Parent().ChildByFieldName("function")
			if fnField != nil && fnField.StartByte() == callee.StartByte() && fnField.EndByte() == callee.EndByte() {
				call = callee.Parent()
			}
		}
		if call == nil {
			notCalls = append(notCalls, fmt.Sprintf("%s:%d:%d", relPath(m.Root, r.File), r.Line, r.Column))
			continue
		}
		args := call.ChildByFieldName("arguments")
		if args == nil {
			notCalls = append(notCalls, fmt.Sprintf("%s:%d:%d", relPath(m.Root, r.File), r.Line, r.Column))
			continue
		}
		aoff, apre, asuf, err := resolveParamPosition(f.src, args, arg, position)
		if err != nil {
			return nil, 0, nil, err
		}
		f.edits = append(f.edits, rewrite.Edit{Start: aoff, End: aoff, Replacement: apre + arg + asuf})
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
