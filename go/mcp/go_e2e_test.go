// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// The six tasks of 🎯T117, each run through sawmill alone and judged by an
// external oracle: `gopls references` for counts, `go build ./... && go vet
// ./...` plus a scope check for edits, and go/ast for the doc audit.
//
// By default they run on testdata/gofixture, which reproduces the shapes in
// mnemo that sawmill got wrong (two packages with a DefaultDir, a method
// called through fields, SPDX headers above `package`, a multi-line call
// with a trailing comma, a file whose only use of os is os.IsNotExist).
// Set SAWMILL_E2E_MNEMO to a mnemo checkout to run them on a copy of it.

type goE2ECase struct {
	// find_references on a package-qualified function.
	refsSymbol, refsDecl string // symbol, and gopls position file:line:col
	// rename of that function; untouched names another package's same name.
	renameTo       string
	untouchedDecl  string // gopls position of the same-named declaration that must survive
	untouchedCount int    // references to it before and after
	// add_parameter.
	addFn, addDecl string
	// find_references on a method.
	methodSymbol, methodDecl string
	methodGroup              string // group header gopls's count belongs to
}

var fixtureCase = goE2ECase{
	refsSymbol:    "backup.DefaultDir",
	refsDecl:      "internal/backup/destination.go:14:6",
	renameTo:      "DirBeside",
	untouchedDecl: "internal/endpoint/endpoint.go:13:6",
	addFn:         "GCOldest",
	addDecl:       "internal/backup/destination.go:22:6",
	methodSymbol:  "DBPath",
	methodDecl:    "internal/store/store.go:24:17",
	methodGroup:   "store.Store.DBPath",
}

var mnemoCase = goE2ECase{
	refsSymbol:    "backup.DefaultDir",
	refsDecl:      "internal/backup/destination.go:31:6",
	renameTo:      "DirBeside",
	untouchedDecl: "internal/endpoint/endpoint.go:237:6",
	addFn:         "GCOldest",
	addDecl:       "internal/backup/worker.go:534:6",
	methodSymbol:  "DBPath",
	methodDecl:    "internal/store/store.go:348:17",
	methodGroup:   "store.Store.DBPath",
}

func requireGoTools(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"go", "gopls"} {
		if _, err := exec.LookPath(bin); err != nil {
			if _, ferr := os.Stat(filepath.Join(os.Getenv("GOPATH"), "bin", bin)); ferr == nil {
				continue
			}
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI for the Go e2e suite: %v", bin, err)
			}
			t.Skipf("%s not installed", bin)
		}
	}
}

// copyTree copies src to dst, skipping .git and build output, and following
// no symlinks. Sibling replace directories (../x) are linked beside dst.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "bin") && path != src {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	gomod, _ := os.ReadFile(filepath.Join(src, "go.mod"))
	for _, m := range regexp.MustCompile(`=>\s*\.\./([^/\s]+)`).FindAllStringSubmatch(string(gomod), -1) {
		link := filepath.Join(filepath.Dir(dst), m[1])
		if _, err := os.Lstat(link); err != nil {
			if err := os.Symlink(filepath.Join(filepath.Dir(src), m[1]), link); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func goEnv() []string { return append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod") }

func runTool(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	bin, err := exec.LookPath(name)
	if err != nil {
		bin = filepath.Join(os.Getenv("GOPATH"), "bin", name)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = goEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// buildVet is the edit oracle.
func buildVet(t *testing.T, dir string) {
	t.Helper()
	runTool(t, dir, "go", "build", "./...")
	runTool(t, dir, "go", "vet", "./...")
}

// goplsRefs is the reference oracle: gopls's own count, declaration excluded.
func goplsRefs(t *testing.T, dir, pos string) int {
	t.Helper()
	out := strings.TrimSpace(runTool(t, dir, "gopls", "references", pos))
	if out == "" {
		return 0
	}
	return len(strings.Split(out, "\n"))
}

// undocumentedExported is the audit oracle: exported top-level functions
// with no doc comment, by go/ast.
func undocumentedExported(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			if d != nil && d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")) && path != dir {
				return filepath.SkipDir
			}
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
		if err != nil {
			return nil
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if ok && fd.Recv == nil && fd.Doc == nil && unicode.IsUpper([]rune(fd.Name.Name)[0]) {
				n++
			}
		}
		return nil
	})
	return n
}

var refLine = regexp.MustCompile(`^\s+\S+\.go:\d+:\d+$`)

// countGroupRefs counts reference lines under the group header that starts
// with header, checking every line is unique.
func countGroupRefs(t *testing.T, out, header string) int {
	t.Helper()
	n, in := 0, false
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, header+" "):
			in = true
		case in && refLine.MatchString(line):
			if seen[line] {
				t.Errorf("duplicate result line %q", line)
			}
			seen[line] = true
			n++
		case in:
			in = false
		}
	}
	return n
}

func mustCall(t *testing.T, h *Handler, tool string, args map[string]any) string {
	t.Helper()
	text, isErr, err := h.Call(tool, args)
	t.Logf("%s → %d bytes\n%s", tool, len(text), text)
	if err != nil || isErr {
		t.Fatalf("%s %v: isErr=%v err=%v\n%s", tool, args, isErr, err, text)
	}
	return text
}

func applyPending(t *testing.T, h *Handler) {
	t.Helper()
	mustCall(t, h, "apply", map[string]any{"confirm": true})
}

func TestGoVerbsE2EFixture(t *testing.T) {
	requireGoTools(t)
	runGoE2E(t, "testdata/gofixture", fixtureCase)
}

func TestGoVerbsE2EMnemo(t *testing.T) {
	src := os.Getenv("SAWMILL_E2E_MNEMO")
	if src == "" {
		t.Skip("set SAWMILL_E2E_MNEMO to a mnemo checkout to run the suite on a copy of it")
	}
	requireGoTools(t)
	runGoE2E(t, src, mnemoCase)
}

func runGoE2E(t *testing.T, src string, c goE2ECase) {
	src, _ = filepath.Abs(src)
	// Each edit task gets a fresh copy, so one task's edits cannot mask
	// another's faults.
	fresh := func(t *testing.T) (string, *Handler) {
		dir := filepath.Join(t.TempDir(), filepath.Base(src))
		copyTree(t, src, dir)
		buildVet(t, dir)
		h := closedAtEnd(t, NewHandler())
		return dir, h
	}

	t.Run("references_qualified_function", func(t *testing.T) {
		dir, h := fresh(t)
		want := goplsRefs(t, dir, c.refsDecl)
		out := mustCall(t, h, "find_references", map[string]any{"root": dir, "symbol": c.refsSymbol})
		if got := countGroupRefs(t, out, c.refsSymbol); got != want {
			t.Errorf("find_references %s: %d references, gopls says %d\n%s", c.refsSymbol, got, want, out)
		}
		// The bare name lists both declarations, labelled by package.
		_, bare := splitGoSymbol(c.refsSymbol)
		out = mustCall(t, h, "find_references", map[string]any{"root": dir, "symbol": bare})
		if !strings.Contains(out, c.refsSymbol+" ") || strings.Count(out, "."+bare+" (") < 2 {
			t.Errorf("bare %s should list each declaring package separately:\n%s", bare, out)
		}
	})

	t.Run("rename_shared_name", func(t *testing.T) {
		dir, h := fresh(t)
		before := goplsRefs(t, dir, c.untouchedDecl)
		_, bare := splitGoSymbol(c.refsSymbol)
		// Ambiguous: refused, nothing pending.
		text, isErr, _ := h.Call("rename", map[string]any{"root": dir, "from": bare, "to": c.renameTo})
		if !isErr || !strings.Contains(text, "nothing renamed") {
			t.Fatalf("ambiguous rename of %s should be refused, got isErr=%v:\n%s", bare, isErr, text)
		}
		out := mustCall(t, h, "rename", map[string]any{"root": dir, "from": c.refsSymbol, "to": c.renameTo})
		if len(out) > 1500 {
			t.Errorf("rename preview is %d bytes, want under 1500 by default", len(out))
		}
		applyPending(t, h)
		buildVet(t, dir)
		if after := goplsRefs(t, dir, c.untouchedDecl); after != before {
			t.Errorf("rename touched the other package's %s: %d references before, %d after", bare, before, after)
		}
		declSrc, _ := os.ReadFile(filepath.Join(dir, strings.Split(c.refsDecl, ":")[0]))
		if !strings.Contains(string(declSrc), "func "+c.renameTo+"(") {
			t.Errorf("declaration was not renamed to %s", c.renameTo)
		}
	})

	t.Run("add_parameter", func(t *testing.T) {
		dir, h := fresh(t)
		calls := goplsRefs(t, dir, c.addDecl)
		out := mustCall(t, h, "add_parameter", map[string]any{
			"root": dir, "function": c.addFn, "param_name": "dryRun", "param_type": "bool", "default_value": "false",
		})
		applyPending(t, h)
		buildVet(t, dir)
		declFile := filepath.Join(dir, strings.Split(c.addDecl, ":")[0])
		src, _ := os.ReadFile(declFile)
		if !strings.Contains(string(src), "dryRun bool)") {
			t.Errorf("declaration lacks `dryRun bool`:\n%s", out)
		}
		if !strings.Contains(out, "at "+strconv.Itoa(calls)+" call site(s)") {
			t.Errorf("want %d call sites updated (gopls references):\n%s", calls, out)
		}
	})

	t.Run("references_method", func(t *testing.T) {
		dir, h := fresh(t)
		want := goplsRefs(t, dir, c.methodDecl)
		out := mustCall(t, h, "find_references", map[string]any{"root": dir, "symbol": c.methodSymbol})
		if got := countGroupRefs(t, out, c.methodGroup); got != want || want == 0 {
			t.Errorf("find_references %s: %s has %d, gopls says %d\n%s", c.methodSymbol, c.methodGroup, got, want, out)
		}
	})

	t.Run("migrate_with_imports", func(t *testing.T) {
		dir, h := fresh(t)
		out := mustCall(t, h, "migrate_pattern", map[string]any{
			"root":        dir,
			"old_pattern": "os.IsNotExist($e)",
			"new_pattern": "errors.Is($e, fs.ErrNotExist)",
			"add_import":  []any{"io/fs", "errors"},
		})
		if len(out) > 2048 {
			t.Errorf("migrate preview is %d bytes, want under 2 KB by default", len(out))
		}
		applyPending(t, h)
		buildVet(t, dir)
		if out := grepCount(t, dir, "os.IsNotExist("); out != 0 {
			t.Errorf("%d os.IsNotExist calls remain", out)
		}
	})

	t.Run("audit_undocumented_exported", func(t *testing.T) {
		dir, h := fresh(t)
		want := undocumentedExported(t, dir)
		out := mustCall(t, h, "query", map[string]any{
			"root": dir, "kind": "function", "exported": true, "undocumented": true, "format": "json", "path": ".go",
		})
		got := strings.Count(out, `"file":`)
		if len(out) > 400*want+200 {
			t.Errorf("audit output is %d bytes for %d results; snippets should be one line", len(out), want)
		}
		if got != want {
			t.Errorf("audit found %d undocumented exported functions, go/ast says %d\n%s", got, want, out)
		}
	})
}

func grepCount(t *testing.T, dir, needle string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") {
			data, _ := os.ReadFile(path)
			n += strings.Count(string(data), needle)
		}
		return nil
	})
	return n
}
