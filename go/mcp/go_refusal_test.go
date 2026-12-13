// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
)

// The edit invariant (gosem.go): when an edit's inputs do not line up with
// the bytes it would change, the verb refuses instead of guessing.

// goModule writes a throwaway module and returns its directory.
func goModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mod")
	files["go.mod"] = "module example.com/mod\n\ngo 1.22\n"
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func callRefused(t *testing.T, h *Handler, tool string, args map[string]any, want string) {
	t.Helper()
	text, isErr, err := h.Call(tool, args)
	if err != nil || !isErr || !strings.Contains(text, want) {
		t.Fatalf("%s %v should be refused with %q; got isErr=%v err=%v:\n%s", tool, args, want, isErr, err, text)
	}
	h.mu.Lock()
	pending := h.phase != nil && h.phase.pending != nil
	h.mu.Unlock()
	if pending {
		t.Fatalf("%s refused but left a pending change", tool)
	}
}

// High 1: an anchor that is not on the name is refused, never passed on.
func TestGoRenameRefusesUnmatchedAnchor(t *testing.T) {
	requireGoTools(t)
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	// store.go line 24: `func (s *Store) DBPath() string { return s.path }`;
	// column 10 is on Store.
	args := map[string]any{"root": dir, "path": "internal/store/store.go", "from": "DBPath", "to": "Path2", "line": 24, "column": 10}
	callRefused(t, h, "rename", args, "the anchor is not on \"DBPath\"")
	args["from"] = "Missing"
	callRefused(t, h, "rename", args, "the anchor is not on \"Missing\"")
	args["column"] = 1
	callRefused(t, h, "rename", args, "the line does not contain the identifier \"Missing\"")
	src, _ := os.ReadFile(filepath.Join(dir, "internal/store/store.go"))
	if !strings.Contains(string(src), "type Store struct") {
		t.Fatal("Store was renamed")
	}
	// On the name itself, the same anchor renames.
	args = map[string]any{"root": dir, "path": "internal/store/store.go", "from": "DBPath", "to": "Path2", "line": 24, "column": 17}
	mustCall(t, h, "rename", args)
	applyPending(t, h)
	buildVet(t, dir)
}

const pairSrc = `package mod

func Pair(a, b int) int { return a - b }

func Mixed(a int, s string) string { return s }

type T struct{}

func (T) Scale(n int) int { return n }

func use() int {
	t := T{}
	_ = Mixed(1, "s")
	return Pair(1, 2) + t.Scale(3) + T.Scale(t, 4) + (*T).Scale(&t, 5)
}

var _ = use
`

// High 2: positions count logical parameters, and a position inside a
// grouped declaration is refused rather than changing a neighbour's type.
func TestGoAddParameterLogicalPositions(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"pair.go": pairSrc})
	h := closedAtEnd(t, NewHandler())
	callRefused(t, h, "add_parameter", map[string]any{"root": dir, "function": "Pair", "param_name": "x", "param_type": "int", "default_value": "9", "position": "2"},
		"falls inside the grouped declaration")

	mustCall(t, h, "add_parameter", map[string]any{"root": dir, "function": "Pair", "param_name": "x", "param_type": "int", "default_value": "9", "position": "1"})
	applyPending(t, h)
	mustCall(t, h, "add_parameter", map[string]any{"root": dir, "function": "Mixed", "param_name": "ok", "param_type": "bool", "default_value": "true", "position": "2"})
	applyPending(t, h)
	buildVet(t, dir)
	src, _ := os.ReadFile(filepath.Join(dir, "pair.go"))
	for _, want := range []string{"func Pair(x int, a, b int) int", "Pair(9, 1, 2)", "func Mixed(a int, ok bool, s string)", `Mixed(1, true, "s")`} {
		if !strings.Contains(string(src), want) {
			t.Errorf("missing %q:\n%s", want, src)
		}
	}
}

// High 3: a method expression passes the receiver first; the new argument
// goes after it.
func TestGoAddParameterMethodExpression(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"pair.go": pairSrc})
	h := closedAtEnd(t, NewHandler())
	mustCall(t, h, "add_parameter", map[string]any{"root": dir, "function": "T.Scale", "param_name": "k", "param_type": "int", "default_value": "7", "position": "first"})
	applyPending(t, h)
	buildVet(t, dir)
	src, _ := os.ReadFile(filepath.Join(dir, "pair.go"))
	for _, want := range []string{"func (T) Scale(k int, n int) int", "t.Scale(7, 3)", "T.Scale(t, 7, 4)", "(*T).Scale(&t, 7, 5)"} {
		if !strings.Contains(string(src), want) {
			t.Errorf("missing %q:\n%s", want, src)
		}
	}
}

// Medium 6: a method in an interface contract is refused, not half-changed.
func TestGoAddParameterRefusesInterfaceMethods(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"i.go": `package mod

type Sizer interface{ Size() int }

type Box struct{}

func (Box) Size() int { return 1 }

var _ Sizer = Box{}
`})
	h := closedAtEnd(t, NewHandler())
	base := map[string]any{"root": dir, "param_name": "x", "param_type": "int", "default_value": "0"}
	base["function"] = "Sizer.Size"
	callRefused(t, h, "add_parameter", base, "is an interface method")
	base["function"] = "Box.Size"
	callRefused(t, h, "add_parameter", base, "satisfies an interface method")
}

// High 5: concurrent calls on one session each run against their own root.
func TestBindAndDispatchAreOneStep(t *testing.T) {
	a := goModule(t, map[string]string{"a.go": "package mod\n\nfunc OnlyInA() {}\n"})
	b := goModule(t, map[string]string{"b.go": "package mod\n\nfunc OnlyInB() {}\n"})
	h := closedAtEnd(t, NewHandler())
	var wg sync.WaitGroup
	errs := make(chan string, 40)
	for i := 0; i < 20; i++ {
		for _, c := range []struct{ root, name string }{{a, "OnlyInA"}, {b, "OnlyInB"}} {
			wg.Add(1)
			go func(root, name string) {
				defer wg.Done()
				text, isErr, err := h.Call("query", map[string]any{"root": root, "kind": "function", "name": name})
				if err != nil || isErr || !strings.Contains(text, name) {
					errs <- fmt.Sprintf("query %s in %s: %s", name, root, text)
				}
			}(c.root, c.name)
		}
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// Medium 7: generic receivers with several type parameters.
func TestGoReceiverTypeGeneric(t *testing.T) {
	src := []byte("package p\n\ntype Map[K comparable, V any] struct{}\n\nfunc (m *Map[K, V]) Get(k K) V { var v V; return v }\nfunc (m Map[K, V]) Len() int { return 0 }\n")
	tree, err := forest.ParseSource(src, adapters.ForExtension("go"))
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	for _, d := range goDeclsInFile("p.go", src, tree) {
		if d.Kind == "method" && d.Receiver != "Map" {
			t.Errorf("%s: receiver %q, want Map", d.Name, d.Receiver)
		}
	}
}

// Medium 8: an error that was already there does not block apply, a new one
// does even when an old one was fixed, and an unchecked file is reported.
func TestParseGateComparesLocations(t *testing.T) {
	old := []byte("package p\n\nfunc a() { x := }\n\nfunc b() {}\n")
	moved := []byte("package p\n\n// moved down\nfunc a() { x := }\n\nfunc b() {}\n")
	if r, _ := parseGate("/", []forest.FileChange{{Path: "/p.go", Original: old, NewSource: moved}}); r != "" {
		t.Errorf("a pre-existing error that only moved should not block:\n%s", r)
	}
	swapped := []byte("package p\n\nfunc a() { x := 1 }\n\nfunc b() { y := }\n")
	if r, _ := parseGate("/", []forest.FileChange{{Path: "/p.go", Original: old, NewSource: swapped}}); !strings.Contains(r, "p.go:5") {
		t.Errorf("fixing one error and adding another must still refuse:\n%s", r)
	}
	huge := []byte("package p\n\nvar s = \"" + strings.Repeat("x", 3<<20) + "\"\n")
	_, notes := parseGate("/", []forest.FileChange{{Path: "/big.go", Original: nil, NewSource: huge}})
	if len(notes) != 1 || !strings.Contains(notes[0], "not syntax-checked") {
		t.Errorf("an unchecked file should be reported, got %v", notes)
	}
}

// Re-check 1: a column past the end of its line is refused, not carried
// onto the next line.
func TestGoRenameRefusesColumnPastLineEnd(t *testing.T) {
	requireGoTools(t)
	dir := fixtureCopy(t)
	h := closedAtEnd(t, NewHandler())
	// Line 23 is "// DBPath returns the database file." (37 bytes); column
	// 60 would land on line 24's DBPath if it ran on.
	callRefused(t, h, "rename", map[string]any{"root": dir, "path": "internal/store/store.go", "from": "DBPath", "to": "P", "line": 23, "column": 60},
		"has no line 23 column 60")
	if off, ok := byteOffsetForLineCol([]byte("ab\ncd\n"), 1, 4); ok {
		t.Errorf("column 4 on a 2-byte line resolved to offset %d", off)
	}
	if off, ok := byteOffsetForLineCol([]byte("ab\ncd\n"), 1, 3); !ok || off != 2 {
		t.Errorf("end-of-line column: %d %v", off, ok)
	}
}

// Re-check 1, sibling: an identifier spelled like the name inside a comment
// or string is not an occurrence.
func TestGoRenameLineAnchorIgnoresCommentsAndStrings(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"a.go": "package mod\n\nfunc Grow() int { return 1 }\n\nvar x = Grow() // Grow \"Grow\"\n"})
	h := closedAtEnd(t, NewHandler())
	mustCall(t, h, "rename", map[string]any{"root": dir, "path": "a.go", "from": "Grow", "to": "Expand", "line": 5})
	applyPending(t, h)
	buildVet(t, dir)
}

const methodExprSrc = `package mod

type Box[T any] struct{ v T }

func (b Box[T]) Put(xs ...T) int { return len(xs) }

type Crate = Box[int]

func use() int {
	b := Box[int]{}
	return b.Put(1, 2) + Box[int].Put(b, 3) + Crate.Put(b) + Crate.Put(b, 4, 5)
}

var _ = use
`

// Re-check 3: method expressions through an alias and a generic
// instantiation take the new argument after the receiver, also when the
// method is variadic.
func TestGoAddParameterMethodExpressionAliasGeneric(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"box.go": methodExprSrc})
	h := closedAtEnd(t, NewHandler())
	mustCall(t, h, "add_parameter", map[string]any{"root": dir, "function": "Box.Put", "param_name": "tag", "param_type": "string", "default_value": `"t"`, "position": "first"})
	applyPending(t, h)
	buildVet(t, dir)
	src, _ := os.ReadFile(filepath.Join(dir, "box.go"))
	for _, want := range []string{"func (b Box[T]) Put(tag string, xs ...T) int", `b.Put("t", 1, 2)`, `Box[int].Put(b, "t", 3)`, `Crate.Put(b, "t")`, `Crate.Put(b, "t", 4, 5)`} {
		if !strings.Contains(string(src), want) {
			t.Errorf("missing %q:\n%s", want, src)
		}
	}
}

// Re-check 5: a comma that ends a trailing comment is not a separator; the
// appended argument goes after the last argument, outside the comment.
func TestGoAddParameterTrailingCommentComma(t *testing.T) {
	requireGoTools(t)
	dir := goModule(t, map[string]string{"c.go": `package mod

func Sum(a, b int) int { return a + b }

var total = Sum(
	1,
	2, // the second one, then,
)
`})
	buildVet(t, dir)
	h := closedAtEnd(t, NewHandler())
	mustCall(t, h, "add_parameter", map[string]any{"root": dir, "function": "Sum", "param_name": "c", "param_type": "int", "default_value": "3"})
	applyPending(t, h)
	buildVet(t, dir)
	src, _ := os.ReadFile(filepath.Join(dir, "c.go"))
	if !strings.Contains(string(src), "2, 3, // the second one, then,") {
		t.Errorf("argument not placed after the last argument:\n%s", src)
	}
}
