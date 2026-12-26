// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	tree_sitter "github.com/marcelocantos/sawmill/tscompat"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/bisect"
	"github.com/marcelocantos/sawmill/codegen"
	"github.com/marcelocantos/sawmill/exemplar"
	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/gitindex"
	"github.com/marcelocantos/sawmill/gitrepo"
	"github.com/marcelocantos/sawmill/jsengine"
	"github.com/marcelocantos/sawmill/lspclient"
	"github.com/marcelocantos/sawmill/merge"
	"github.com/marcelocantos/sawmill/model"
	"github.com/marcelocantos/sawmill/rewrite"
	"github.com/marcelocantos/sawmill/semdiff"
	"github.com/marcelocantos/sawmill/store"
	"github.com/marcelocantos/sawmill/transform"
)

//go:embed agents-guide.md
var embeddedAgentsGuide string

// AgentsGuide returns the embedded agents-guide.md content, for callers
// outside the package (notably the CLI's --help-agent flag).
func AgentsGuide() string { return embeddedAgentsGuide }

// requireString returns the string argument named key, or an error if absent/empty.
func requireString(args map[string]any, key string) (string, error) {
	v, ok := args[key].(string)
	if !ok || v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return v, nil
}

// optString returns the string argument named key, or "" if absent/not a string.
func optString(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

// optBool returns the bool argument named key, or false if absent.
func optBool(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

// optInt returns the int argument named key, or 0 if absent / not numeric.
// MCP JSON delivers numbers as float64; we accept ints too for completeness.
func optInt(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// ptr returns a pointer to s, or nil if s == "".
func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// requireModel returns the active model or an error if parse has not been called.
func (h *Handler) requireModel() (*model.CodebaseModel, error) {
	if h.phase == nil {
		return nil, fmt.Errorf("no project bound: pass root=<project directory> (or an absolute path argument) to this call")
	}
	return h.phase.model, nil
}

// ---- parse ----------------------------------------------------------------

func (h *Handler) handleParse(args map[string]any) (string, bool, error) {
	path := optString(args, "path")

	h.mu.Lock()
	defer h.mu.Unlock()

	if path == "" && h.phase != nil {
		// No path and model already loaded — re-use it, the watcher keeps
		// the underlying state in sync.
	} else {
		if path == "" {
			return "path is required when no model is pre-loaded", true, nil
		}
		// A file names the project it belongs to, not a root of its own.
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			path = projectRootFor(path)
		}
		// Switch (or first-time) load. Release any previously-borrowed model
		// before acquiring the new one.
		if h.phase != nil && h.phase.release != nil {
			h.phase.release()
		}
		h.phase = nil

		loader := h.loader
		if loader == nil {
			loader = directLoader
		}
		m, release, err := loader(path)
		if err != nil {
			return fmt.Sprintf("parsing %q: %v", path, err), true, nil
		}
		h.phase = &boundPhase{model: m, release: release}
	}
	m := h.phase.model
	// A pooled model loaded by another session may have no watcher.
	warnings, err := m.Refresh()
	if err != nil {
		return fmt.Sprintf("refreshing %s: %v", m.Root, err), true, nil
	}

	// Build summary from the store (avoids ForestSnapshot).
	fileCount, err := m.Store.FileCount()
	if err != nil {
		return fmt.Sprintf("counting files: %v", err), true, nil
	}
	extSummary, err := m.Store.LanguageSummary()
	if err != nil {
		return fmt.Sprintf("language summary: %v", err), true, nil
	}
	// Map extensions to human-readable language names via adapters.
	summary := make(map[string]int, len(extSummary))
	for ext, count := range extSummary {
		lang := ext
		if adapter := adapters.ForExtension(ext); adapter != nil {
			if id := adapter.LSPLanguageID(); id != "" {
				lang = id
			}
		}
		summary[lang] += count
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Parsed %d file(s) in %s\n", fileCount, m.Root)
	for lang, count := range summary {
		fmt.Fprintf(&sb, "  %s: %d\n", lang, count)
	}
	if err := m.WatchFailure(); err != nil {
		fmt.Fprintf(&sb, "WARNING: not watching this tree: %v\n", err)
	}

	sb.WriteString(formatRefreshWarnings(warnings))
	return sb.String(), false, nil
}

// ---- rename ---------------------------------------------------------------

func (h *Handler) handleRename(args map[string]any) (string, bool, error) {
	from, err := requireString(args, "from")
	if err != nil {
		return err.Error(), true, nil
	}
	to, err := requireString(args, "to")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	// Optional binding anchor: byte offset, or 1-based line + column.
	hasOffset := false
	var fixedOffset uint
	if rawOff, ok := args["offset"]; ok && rawOff != nil {
		fixedOffset = uint(optInt(args, "offset"))
		hasOffset = true
	}
	line, col := 0, 0
	if _, hasLine := args["line"]; hasLine && !hasOffset {
		line = optInt(args, "line")
		if line < 1 {
			return "line must be 1-based (>= 1)", true, nil
		}
		col = optInt(args, "column")
		if col < 1 {
			col = 1
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	// Go renames go through gopls, which renames the one object `from`
	// denotes and every use of it, qualified or not, and refuses a rename
	// that would not type-check.
	if goChanges, refusal, handled := h.renameGo(m, accessors, from, to, pathFilter, hasOffset, fixedOffset, line, col); handled {
		if refusal != "" {
			return refusal, true, nil
		}
		for i := range goChanges {
			if format {
				goChanges[i].NewSource, _ = rewrite.FormatSource(adapters.ForExtension("go"), goChanges[i].NewSource)
			}
			diffs = append(diffs, rewrite.UnifiedDiff(goChanges[i].Path, goChanges[i].Original, goChanges[i].NewSource))
		}
		h.phase.pending = &PendingChanges{Changes: goChanges, Diffs: diffs}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Renamed %q → %q in %d file(s) (gopls). Call apply to write changes.\n\n", from, to, len(goChanges))
		h.writeDiffs(&sb, args, diffs)
		return sb.String(), false, nil
	}

	for _, acc := range accessors {
		if isGoPath(acc.Path()) {
			continue
		}
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			var opts *rewrite.RenameOpts
			if hasOffset {
				off := fixedOffset
				opts = &rewrite.RenameOpts{Offset: &off}
			} else if line > 0 {
				off, ok := byteOffsetForLineCol(source, line, col)
				if !ok {
					return nil // line past EOF in this file — skip
				}
				opts = &rewrite.RenameOpts{Offset: &off}
			}
			newSource, rerr := rewrite.RenameInFileOpts(source, tree, acc.Adapter(), from, to, opts)
			if rerr != nil {
				return rerr
			}
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("renaming in %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return fmt.Sprintf("No occurrences of %q found.", from), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Renamed %q → %q in %d file(s). Call apply to write changes.\n\n", from, to, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// renameGo handles a rename whose target is Go. handled is false when the
// rename has nothing to do with Go code, and the text-based rename for other
// languages proceeds. When handled, either changes holds gopls's edits or
// refusal says why nothing was renamed.
func (h *Handler) renameGo(m *model.CodebaseModel, accessors []*forest.FileAccessor, from, to, pathFilter string, hasOffset bool, offset uint, line, col int) (changes []forest.FileChange, refusal string, handled bool) {
	var goFiles []string
	for _, acc := range accessors {
		if isGoPath(acc.Path()) {
			goFiles = append(goFiles, acc.Path())
		}
	}
	if len(goFiles) == 0 {
		return nil, "", false
	}
	if strings.ContainsAny(to, ". ") {
		return nil, fmt.Sprintf("to must be a bare identifier, got %q", to), true
	}
	quals, bare := splitGoSymbol(from)

	if hasOffset || line > 0 {
		// An anchor names a position in one file.
		if len(goFiles) != 1 {
			return nil, fmt.Sprintf("An anchored Go rename needs path to name exactly one file; %q matches %d Go files.", pathFilter, len(goFiles)), true
		}
		file := goFiles[0]
		src, err := os.ReadFile(file)
		if err != nil {
			return nil, err.Error(), true
		}
		if hasOffset {
			line, col = lineColForOffset(src, offset)
		}
		off, ok := byteOffsetForLineCol(src, line, col)
		if !ok {
			return nil, fmt.Sprintf("%s has no line %d column %d; nothing renamed.", relPath(m.Root, file), line, col), true
		}
		// The anchor must sit on an occurrence of the name. A line anchor
		// with no column (column 1) may instead name a line holding exactly
		// one occurrence. Anything else is refused: passing a position that
		// is not `from` to gopls renames whatever is there.
		at, refusal := resolveAnchor(src, off, col, bare)
		if refusal != "" {
			return nil, fmt.Sprintf("%s:%d:%d: %s; nothing renamed.", relPath(m.Root, file), line, col, refusal), true
		}
		line, col = lineColForOffset(src, at)
		changes, err := goRenameChanges(m, file, line, col, bare, to)
		if err != nil {
			return nil, err.Error(), true
		}
		if len(changes) == 0 {
			return nil, fmt.Sprintf("No occurrences of %q found at %s:%d:%d.", from, relPath(m.Root, file), line, col), true
		}
		return changes, "", true
	}

	decls, err := findGoDecls(m, from, pathFilter)
	if err != nil {
		return nil, err.Error(), true
	}
	switch {
	case len(decls) == 1:
		d := decls[0]
		changes, err := goRenameChanges(m, d.File, d.Line, d.Col, d.Name, to)
		if err != nil {
			return nil, err.Error(), true
		}
		return changes, "", true
	case len(decls) > 1:
		return nil, fmt.Sprintf("%q names %d Go declarations; nothing renamed. Qualify it (pkg.Name, Type.Method) or pass path (and line+column) to pick one:\n%s",
			from, len(decls), describeGoDecls(m.Root, decls)), true
	}
	if len(quals) > 0 {
		return nil, fmt.Sprintf("No Go declaration named %q.", from), true
	}
	// Not a package-level name. If Go code uses it, it is a local, a
	// parameter or a label: those need an anchor, because the name alone
	// does not say which one.
	for _, f := range goFiles {
		if src, err := os.ReadFile(f); err == nil && containsIdentifierToken(src, bare) {
			return nil, fmt.Sprintf("%q is not a package-level Go declaration (it may be a local or parameter). Pass path (one file) with line and column of an occurrence to rename it.", from), true
		}
	}
	return nil, "", false
}

// lineColForOffset converts a byte offset to a 1-based line and byte column.
func lineColForOffset(src []byte, off uint) (int, int) {
	if off > uint(len(src)) {
		off = uint(len(src))
	}
	line, col := 1, 1
	for i := uint(0); i < off; i++ {
		if src[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// resolveAnchor finds the occurrence of name an anchor at off names, by the
// syntax tree: the identifier under off must be name; failing that, an
// anchor at column 1 (a bare line anchor) may name a line holding exactly
// one identifier spelled name. Occurrences in comments and strings are not
// identifiers and never count.
func resolveAnchor(src []byte, off uint, col int, name string) (uint, string) {
	tree, err := forest.ParseSource(src, adapters.ForExtension("go"))
	if err != nil || tree == nil {
		return 0, "the file does not parse"
	}
	defer tree.Close()
	isIdentKind := func(k string) bool {
		switch k {
		case "identifier", "field_identifier", "type_identifier", "package_identifier", "label_name":
			return true
		}
		return false
	}
	if n := tree.RootNode().DescendantForByteRange(off, off); n != nil && isIdentKind(n.Kind()) && string(src[n.StartByte():n.EndByte()]) == name {
		return n.StartByte(), ""
	}
	if col > 1 {
		return 0, fmt.Sprintf("the anchor is not on %q", name)
	}
	row := uint(bytes.Count(src[:off], []byte("\n")))
	var hits []uint
	var walk func(n *tree_sitter.Node)
	walk = func(n *tree_sitter.Node) {
		if n == nil || uint(n.StartPosition().Row) > row || uint(n.EndPosition().Row) < row {
			return
		}
		if isIdentKind(n.Kind()) && uint(n.StartPosition().Row) == row && string(src[n.StartByte():n.EndByte()]) == name {
			hits = append(hits, n.StartByte())
			return
		}
		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(tree.RootNode())
	switch len(hits) {
	case 1:
		return hits[0], ""
	case 0:
		return 0, fmt.Sprintf("the line does not contain the identifier %q", name)
	}
	return 0, fmt.Sprintf("the line contains %q %d times; give the column of the one to rename", name, len(hits))
}

// byteOffsetForLineCol converts a 1-based line and column to a byte offset.
// column 1 is the first character on the line. Returns ok=false if line is
// past the end of source.
func byteOffsetForLineCol(source []byte, line, col int) (uint, bool) {
	if line < 1 {
		return 0, false
	}
	if col < 1 {
		col = 1
	}
	lineStart := 0
	for cur := 1; cur < line; cur++ {
		nl := bytes.IndexByte(source[lineStart:], '\n')
		if nl < 0 {
			return 0, false
		}
		lineStart += nl + 1
	}
	lineEnd := len(source)
	if nl := bytes.IndexByte(source[lineStart:], '\n'); nl >= 0 {
		lineEnd = lineStart + nl
	}
	// A column past the end of its line names nothing on that line; it
	// must not run on into the next one.
	off := lineStart + (col - 1)
	if off > lineEnd {
		return 0, false
	}
	return uint(off), true
}

// ---- query ----------------------------------------------------------------

func (h *Handler) handleQuery(args map[string]any) (string, bool, error) {
	kind := optString(args, "kind")
	name := optString(args, "name")
	fileFilter := optString(args, "file")
	rawQuery := optString(args, "raw_query")
	capture := optString(args, "capture")
	pathFilter := optString(args, "path")
	format := optString(args, "format")
	exportedOnly := optBool(args, "exported")
	fullText := optBool(args, "full_text")
	undocumentedOnly := optBool(args, "undocumented")
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return fmt.Sprintf("invalid format %q (want \"text\" or \"json\")", format), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var matchSpec *transform.Match
	if rawQuery != "" {
		matchSpec = transform.RawMatch(rawQuery, capture)
	} else if kind != "" {
		matchSpec = transform.AbstractMatch(kind, name, fileFilter)
	} else {
		return "provide either kind or raw_query", true, nil
	}

	var results []forest.QueryResult
	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}
	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			fileResults, qerr := transform.QuerySource(source, tree, acc.Adapter(), acc.Path(), matchSpec)
			if qerr != nil {
				return qerr
			}
			results = append(results, fileResults...)
			return nil
		})
		if err != nil {
			return fmt.Sprintf("querying %s: %v", acc.Path(), err), true, nil
		}
	}

	if exportedOnly || undocumentedOnly {
		results = filterQueryResults(results, exportedOnly, undocumentedOnly)
	}
	// A match's text is its first line unless asked otherwise: a function
	// match is otherwise its whole body, and an audit of 50 functions came
	// back as 418 KB.
	if !fullText {
		for i := range results {
			results[i].Text = firstLine(results[i].Text)
		}
	}

	if format == "json" {
		matches := make([]QueryMatch, 0, len(results))
		for _, r := range results {
			matches = append(matches, QueryMatch{
				File:    r.Path,
				Line:    int(r.StartLine),
				Column:  int(r.StartCol),
				Kind:    r.Kind,
				Name:    r.Name,
				Snippet: r.Text,
			})
		}
		out, err := json.MarshalIndent(matches, "", "  ")
		if err != nil {
			return fmt.Sprintf("marshalling: %v", err), true, nil
		}
		return string(out), false, nil
	}

	if len(results) == 0 {
		return "No matches found.", false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d match(es):\n", len(results))
	for _, r := range results {
		if r.Name != "" {
			fmt.Fprintf(&sb, "  %s:%d:%d  [%s] %s\n    %s\n", r.Path, r.StartLine, r.StartCol, r.Kind, r.Name, r.Text)
		} else {
			fmt.Fprintf(&sb, "  %s:%d:%d  [%s]\n    %s\n", r.Path, r.StartLine, r.StartCol, r.Kind, r.Text)
		}
	}
	return sb.String(), false, nil
}

// firstLine returns text up to its first newline, capped at 200 bytes.
func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i] + " …"
	}
	if len(text) > 200 {
		text = text[:200] + " …"
	}
	return text
}

// filterQueryResults keeps results whose name is exported (starts with an
// upper-case letter, Go's rule) and/or that have no comment on the line
// directly above them (a doc comment, in Go, Rust, Java, C# and most others).
func filterQueryResults(results []forest.QueryResult, exported, undocumented bool) []forest.QueryResult {
	sources := map[string][]string{}
	var out []forest.QueryResult
	for _, r := range results {
		if exported {
			if r.Name == "" || !unicode.IsUpper([]rune(r.Name)[0]) {
				continue
			}
		}
		if undocumented {
			lines, ok := sources[r.Path]
			if !ok {
				src, _ := os.ReadFile(r.Path)
				lines = strings.Split(string(src), "\n")
				sources[r.Path] = lines
			}
			if i := int(r.StartLine) - 2; i >= 0 && i < len(lines) {
				prev := strings.TrimSpace(lines[i])
				if strings.HasPrefix(prev, "//") || strings.HasPrefix(prev, "*") || strings.HasSuffix(prev, "*/") || strings.HasPrefix(prev, "#") || strings.HasPrefix(prev, "///") {
					continue
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// ---- find_symbol ----------------------------------------------------------

func (h *Handler) handleFindSymbol(args map[string]any) (string, bool, error) {
	symbol, err := requireString(args, "symbol")
	if err != nil {
		return err.Error(), true, nil
	}
	kind := optString(args, "kind")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	records, err := m.FindSymbols(symbol, kind)
	if err != nil {
		return fmt.Sprintf("finding symbols: %v", err), true, nil
	}

	if len(records) == 0 {
		return fmt.Sprintf("Symbol %q not found.", symbol), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d occurrence(s) of %q:\n", len(records), symbol)
	for _, r := range records {
		fmt.Fprintf(&sb, "  %s:%d  [%s] %s\n", r.FilePath, r.StartLine, r.Kind, r.Name)
	}
	return sb.String(), false, nil
}

// ---- search_code ----------------------------------------------------------

func (h *Handler) handleSearchCode(args map[string]any) (string, bool, error) {
	query, err := requireString(args, "query")
	if err != nil {
		return err.Error(), true, nil
	}
	kind := optString(args, "kind")
	pathGlob := optString(args, "path_glob")
	limit := optInt(args, "limit")
	format := optString(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	hits, err := m.SearchCode(query, kind, pathGlob, limit)
	if err != nil {
		return fmt.Sprintf("search_code: %v", err), true, nil
	}

	if format == "json" {
		type jsonHit struct {
			File      string  `json:"file"`
			Line      int     `json:"line"`
			Column    int     `json:"column"`
			EndLine   int     `json:"end_line"`
			EndCol    int     `json:"end_col"`
			StartByte int     `json:"start_byte"`
			EndByte   int     `json:"end_byte"`
			Name      string  `json:"name"`
			Kind      string  `json:"kind"`
			Signature string  `json:"signature,omitempty"`
			Doc       string  `json:"doc,omitempty"`
			Score     float64 `json:"score"`
		}
		out := make([]jsonHit, 0, len(hits))
		for _, h := range hits {
			out = append(out, jsonHit{
				File:      h.FilePath,
				Line:      h.StartLine,
				Column:    h.StartCol,
				EndLine:   h.EndLine,
				EndCol:    h.EndCol,
				StartByte: h.StartByte,
				EndByte:   h.EndByte,
				Name:      h.Name,
				Kind:      h.Kind,
				Signature: h.Signature,
				Doc:       h.Doc,
				Score:     h.Score,
			})
		}
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprintf("marshalling search_code result: %v", err), true, nil
		}
		return string(b), false, nil
	}

	if len(hits) == 0 {
		return fmt.Sprintf("No hits for %q.", query), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d hit(s) for %q:\n", len(hits), query)
	for _, h := range hits {
		fmt.Fprintf(&sb, "  %s:%d  [%s] %s\n", h.FilePath, h.StartLine, h.Kind, h.Name)
		if h.Signature != "" {
			fmt.Fprintf(&sb, "    %s\n", h.Signature)
		}
		if h.Doc != "" {
			doc := h.Doc
			if len(doc) > 160 {
				doc = doc[:160] + "…"
			}
			fmt.Fprintf(&sb, "    doc: %s\n", doc)
		}
	}
	return sb.String(), false, nil
}

// ---- index_status ---------------------------------------------------------

func (h *Handler) handleIndexStatus(args map[string]any) (string, bool, error) {
	format := optString(args, "format")
	h.mu.Lock()
	defer h.mu.Unlock()
	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	type tierJSON struct {
		FileCount        int     `json:"files"`
		EmbedderModel    string  `json:"embedder_model,omitempty"`
		VectorCount      int     `json:"vectors"`
		SummaryPromptID  string  `json:"summary_prompt_id,omitempty"`
		SummariesCurrent int     `json:"summaries_current"`
		SummariesStale   int     `json:"summaries_stale"`
		SummariesCost    float64 `json:"summaries_cost_usd"`
		SummaryFailures  int     `json:"summary_failures"`
		KGEdges          int     `json:"kg_edges"`
	}

	out := tierJSON{}
	out.FileCount, _ = m.Store.FileCount()
	if m.Embedder != nil {
		out.EmbedderModel = m.Embedder.ModelID()
		out.VectorCount, _ = m.Store.EmbeddingCount(m.Embedder.ModelID())
	}
	out.SummaryPromptID = summaryPromptID()
	if status, err := m.Store.SummaryStatusForPrompt(summaryPromptID()); err == nil {
		out.SummariesCurrent = status.SummariesCurrent
		out.SummariesStale = status.SummariesStale
		out.SummariesCost = status.TotalCostUSD
		out.SummaryFailures = status.Failures
		out.KGEdges = status.KGEdges
	}

	if format == "json" {
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprintf("marshalling index_status: %v", err), true, nil
		}
		return string(b), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Index status:\n")
	fmt.Fprintf(&sb, "  files            %d\n", out.FileCount)
	if out.EmbedderModel != "" {
		fmt.Fprintf(&sb, "  embedder         %s (%d vectors)\n", out.EmbedderModel, out.VectorCount)
	} else {
		fmt.Fprintf(&sb, "  embedder         disabled (set SAWMILL_EMBED_MODEL to enable)\n")
	}
	fmt.Fprintf(&sb, "  summary prompt   %s\n", out.SummaryPromptID)
	fmt.Fprintf(&sb, "  summaries        %d current, %d stale, %d failed   $%.4f spent\n",
		out.SummariesCurrent, out.SummariesStale, out.SummaryFailures, out.SummariesCost)
	fmt.Fprintf(&sb, "  kg_edges         %d\n", out.KGEdges)
	return sb.String(), false, nil
}

// summaryPromptID exposes the summary package's PromptID without importing
// it from mcp (which would create an import cycle via model). It's just a
// constant copy kept in sync manually.
func summaryPromptID() string { return "v1" }

// ---- semantic_search ------------------------------------------------------

func (h *Handler) handleSemanticSearch(args map[string]any) (string, bool, error) {
	query, err := requireString(args, "query")
	if err != nil {
		return err.Error(), true, nil
	}
	kind := optString(args, "kind")
	pathGlob := optString(args, "path_glob")
	limit := optInt(args, "limit")
	format := optString(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	ctx := context.Background()
	hits, err := m.SemanticSearch(ctx, query, kind, pathGlob, limit)
	if err != nil {
		return fmt.Sprintf("semantic_search: %v", err), true, nil
	}

	if format == "json" {
		type jsonHit struct {
			File      string   `json:"file"`
			Line      int      `json:"line"`
			Column    int      `json:"column"`
			EndLine   int      `json:"end_line"`
			EndCol    int      `json:"end_col"`
			StartByte int      `json:"start_byte"`
			EndByte   int      `json:"end_byte"`
			Name      string   `json:"name"`
			Kind      string   `json:"kind"`
			Signature string   `json:"signature,omitempty"`
			Doc       string   `json:"doc,omitempty"`
			Score     float64  `json:"score"`
			Why       []string `json:"why"`
		}
		out := make([]jsonHit, 0, len(hits))
		for _, h := range hits {
			out = append(out, jsonHit{
				File:      h.FilePath,
				Line:      h.StartLine,
				Column:    h.StartCol,
				EndLine:   h.EndLine,
				EndCol:    h.EndCol,
				StartByte: h.StartByte,
				EndByte:   h.EndByte,
				Name:      h.Name,
				Kind:      h.Kind,
				Signature: h.Signature,
				Doc:       h.Doc,
				Score:     h.Score,
				Why:       h.Why,
			})
		}
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprintf("marshalling semantic_search: %v", err), true, nil
		}
		return string(b), false, nil
	}

	if len(hits) == 0 {
		return fmt.Sprintf("No hits for %q.", query), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d hit(s) for %q:\n", len(hits), query)
	for _, hit := range hits {
		fmt.Fprintf(&sb, "  %s:%d  [%s] %s   (%.4f, %s)\n",
			hit.FilePath, hit.StartLine, hit.Kind, hit.Name, hit.Score, strings.Join(hit.Why, "+"))
		if hit.Signature != "" {
			fmt.Fprintf(&sb, "    %s\n", hit.Signature)
		}
	}
	return sb.String(), false, nil
}

// ---- central_symbols ------------------------------------------------------

func (h *Handler) handleCentralSymbols(args map[string]any) (string, bool, error) {
	pathGlob := optString(args, "path_glob")
	kind := optString(args, "kind")
	limit := optInt(args, "limit")
	if limit <= 0 {
		limit = 20
	}
	format := optString(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	results, err := m.CentralSymbols(pathGlob, kind, limit)
	if err != nil {
		return fmt.Sprintf("central_symbols: %v", err), true, nil
	}

	if format == "json" {
		type jsonRow struct {
			Name       string  `json:"name"`
			Kind       string  `json:"kind"`
			File       string  `json:"file"`
			Line       int     `json:"line"`
			Column     int     `json:"column"`
			Importance float64 `json:"importance"`
		}
		out := make([]jsonRow, 0, len(results))
		for _, r := range results {
			out = append(out, jsonRow{
				Name:       r.Name,
				Kind:       r.Kind,
				File:       r.FilePath,
				Line:       r.StartLine,
				Column:     r.StartCol,
				Importance: r.Importance,
			})
		}
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprintf("marshalling central_symbols: %v", err), true, nil
		}
		return string(b), false, nil
	}

	if len(results) == 0 {
		return "No central symbols yet — index may be empty or importance has not been computed.", false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Top %d symbol(s) by importance:\n", len(results))
	for i, r := range results {
		fmt.Fprintf(&sb, "  %2d. %-32s [%s] %s:%d  (importance=%.5f)\n",
			i+1, r.Name, r.Kind, r.FilePath, r.StartLine, r.Importance)
	}
	return sb.String(), false, nil
}

// ---- graph_expand ---------------------------------------------------------

func (h *Handler) handleGraphExpand(args map[string]any) (string, bool, error) {
	symbol, err := requireString(args, "symbol")
	if err != nil {
		return err.Error(), true, nil
	}
	direction := optString(args, "direction")
	if direction == "" {
		direction = "forward"
	}
	edgeKind := optString(args, "edge_kind")
	symbolKind := optString(args, "symbol_kind")
	source := optString(args, "source")
	if source == "" {
		source = "syntactic"
	}
	switch source {
	case "syntactic", "semantic", "both":
	default:
		return fmt.Sprintf("source must be \"syntactic\", \"semantic\", or \"both\", got %q", source), true, nil
	}
	format := optString(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if direction != "forward" && direction != "reverse" {
		return fmt.Sprintf("direction must be \"forward\" or \"reverse\", got %q", direction), true, nil
	}
	edges, gerr := m.ExpandGraph(symbol, symbolKind, edgeKind, direction, source)
	if gerr != nil {
		return fmt.Sprintf("graph_expand: %v", gerr), true, nil
	}

	if format == "json" {
		type jsonEdge struct {
			Kind    string `json:"kind"`
			Src     string `json:"src,omitempty"`
			SrcKind string `json:"src_kind,omitempty"`
			SrcFile string `json:"src_file"`
			Dst     string `json:"dst"`
			DstKind string `json:"dst_kind,omitempty"`
			DstFile string `json:"dst_file,omitempty"`
			Line    int    `json:"line"`
			Column  int    `json:"column"`
		}
		out := make([]jsonEdge, 0, len(edges))
		for _, e := range edges {
			out = append(out, jsonEdge{
				Kind:    e.Kind,
				Src:     e.SrcName,
				SrcKind: e.SrcKind,
				SrcFile: e.SrcFile,
				Dst:     e.DstName,
				DstKind: e.DstKind,
				DstFile: e.DstFile,
				Line:    e.StartLine,
				Column:  e.StartCol,
			})
		}
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprintf("marshalling graph_expand: %v", err), true, nil
		}
		return string(b), false, nil
	}

	if len(edges) == 0 {
		return fmt.Sprintf("No %s edges for %q.", direction, symbol), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d %s edge(s) for %q:\n", len(edges), direction, symbol)
	for _, e := range edges {
		src := e.SrcName
		if src == "" {
			src = "<file-scope>"
		}
		dst := e.DstName
		if e.DstFile != "" {
			dst = fmt.Sprintf("%s (%s)", e.DstName, e.DstFile)
		}
		fmt.Fprintf(&sb, "  [%s] %s -> %s   %s:%d\n", e.Kind, src, dst, e.SrcFile, e.StartLine)
	}
	return sb.String(), false, nil
}

// ---- find_references ------------------------------------------------------

func (h *Handler) handleFindReferences(args map[string]any) (string, bool, error) {
	symbol, err := requireString(args, "symbol")
	if err != nil {
		return err.Error(), true, nil
	}
	includeLibraries := optBool(args, "include_libraries")
	pathFilter := optString(args, "path")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var sb strings.Builder

	// Go: one group per declaration the name denotes, each answered by
	// gopls, so backup.DefaultDir and endpoint.DefaultDir stay apart and
	// s.DBPath() counts as a call to (*Store).DBPath.
	goDone := false
	decls, err := findGoDecls(m, symbol, pathFilter)
	if err != nil {
		return fmt.Sprintf("finding %q: %v", symbol, err), true, nil
	}
	if len(decls) > 0 {
		var groups strings.Builder
		failed := ""
		for _, d := range decls {
			refs, err := goReferences(m, d)
			if err != nil {
				failed = err.Error()
				break
			}
			fmt.Fprintf(&groups, "%s (%s, %s:%d): %d reference(s)\n", d.Qualified(), d.Kind, relPath(m.Root, d.File), d.Line, len(refs))
			for _, r := range refs {
				fmt.Fprintf(&groups, "  %s:%d:%d\n", relPath(m.Root, r.File), r.Line, r.Column)
			}
		}
		if failed == "" {
			sb.WriteString(groups.String())
			goDone = true
		} else {
			fmt.Fprintf(&sb, "WARNING: gopls unavailable (%s). Go results below are matched by name and may mix packages.\n", failed)
		}
	}

	// Other languages (and Go without gopls): call edges matched by name.
	_, bare := splitGoSymbol(symbol)
	edges, err := m.ExpandReverse(bare, "", "call")
	if err != nil {
		return fmt.Sprintf("finding references: %v", err), true, nil
	}
	seen := map[string]bool{}
	var sites []string
	for _, e := range edges {
		if goDone && isGoPath(e.SrcFile) {
			continue
		}
		if pathFilter != "" && !strings.Contains(e.SrcFile, pathFilter) {
			continue
		}
		if !includeLibraries {
			if scope, _ := m.Store.FileScope(e.SrcFile); scope == "library" {
				continue
			}
		}
		site := fmt.Sprintf("%s:%d", relPath(m.Root, e.SrcFile), e.StartLine)
		if seen[site] {
			continue
		}
		seen[site] = true
		sites = append(sites, site)
	}
	sort.Strings(sites)
	if len(sites) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%d call site(s) for %q, matched by name:\n", len(sites), bare)
		for _, site := range sites {
			fmt.Fprintf(&sb, "  %s\n", site)
		}
	}

	if sb.Len() == 0 {
		return fmt.Sprintf("No references found for %q.", symbol), false, nil
	}
	return sb.String(), false, nil
}

// ---- transform ------------------------------------------------------------

// transformSpec is the decoded form of a single transform step (used by both
// transform and transform_batch).
type transformSpec struct {
	Kind        string  `json:"kind"`
	Name        string  `json:"name"`
	File        string  `json:"file"`
	RawQuery    string  `json:"raw_query"`
	Capture     string  `json:"capture"`
	Action      string  `json:"action"`
	Code        *string `json:"code"`
	Before      *string `json:"before"`
	After       *string `json:"after"`
	TransformFn string  `json:"transform_fn"`
	Path        string  `json:"path"`
}

func (h *Handler) handleTransform(args map[string]any) (string, bool, error) {
	spec := transformSpec{
		Kind:        optString(args, "kind"),
		Name:        optString(args, "name"),
		File:        optString(args, "file"),
		RawQuery:    optString(args, "raw_query"),
		Capture:     optString(args, "capture"),
		Action:      optString(args, "action"),
		TransformFn: optString(args, "transform_fn"),
		Path:        optString(args, "path"),
	}
	code := optString(args, "code")
	before := optString(args, "before")
	after := optString(args, "after")
	if code != "" {
		spec.Code = &code
	}
	if before != "" {
		spec.Before = &before
	}
	if after != "" {
		spec.After = &after
	}
	format := optBool(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	changes, diffs, err := applyTransformSpec(m, spec, format)
	if err != nil {
		return err.Error(), true, nil
	}

	if len(changes) == 0 {
		return "No matches found; no changes made.", false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Transform produced changes in %d file(s). Call apply to write.\n\n", len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// applyTransformSpec applies a single transformSpec to the model's forest and
// returns the resulting changes and diffs.
func applyTransformSpec(m *model.CodebaseModel, spec transformSpec, format bool) ([]forest.FileChange, []string, error) {
	var matchSpec *transform.Match
	if spec.RawQuery != "" {
		matchSpec = transform.RawMatch(spec.RawQuery, spec.Capture)
	} else if spec.Kind != "" {
		matchSpec = transform.AbstractMatch(spec.Kind, spec.Name, spec.File)
	} else if spec.TransformFn == "" {
		return nil, nil, fmt.Errorf("provide kind, raw_query, or transform_fn")
	}

	// Resolve action (only needed for declarative transforms).
	var action *transform.Action
	if spec.TransformFn == "" {
		if spec.Action == "" {
			return nil, nil, fmt.Errorf("action is required for declarative transforms")
		}
		var err error
		action, err = parseAction(spec.Action, spec.Code, spec.Before, spec.After)
		if err != nil {
			return nil, nil, err
		}
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(spec.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("listing files: %w", err)
	}

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			var newSource []byte
			var terr error

			if spec.TransformFn != "" {
				// JS-based transform.
				queryStr := ""
				if matchSpec != nil {
					queryStr, terr = transform.ResolveQueryStr(acc.Adapter(), matchSpec)
					if terr != nil {
						return fmt.Errorf("resolving query for %s: %w", acc.Path(), terr)
					}
				}
				if queryStr == "" {
					return nil
				}
				newSource, terr = jsengine.RunJSTransform(
					source, tree, queryStr, spec.TransformFn, acc.Path(), acc.Adapter(),
				)
			} else {
				// Declarative match/act transform.
				newSource, terr = transform.TransformSource(source, tree, acc.Adapter(), acc.Path(), matchSpec, action)
			}

			if terr != nil {
				return fmt.Errorf("transforming %s: %w", acc.Path(), terr)
			}

			if string(newSource) == string(source) {
				return nil
			}

			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}

			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}

	return changes, diffs, nil
}

// ---- transform_batch ------------------------------------------------------

func (h *Handler) handleTransformBatch(args map[string]any) (string, bool, error) {
	transformsJSON, err := requireString(args, "transforms")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	var specs []transformSpec
	if err := json.Unmarshal([]byte(transformsJSON), &specs); err != nil {
		return fmt.Sprintf("parsing transforms JSON: %v", err), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	// Apply path filter override from the batch request.
	for i := range specs {
		if pathFilter != "" && specs[i].Path == "" {
			specs[i].Path = pathFilter
		}
	}

	var allChanges []forest.FileChange
	var allDiffs []string

	// Track accumulated new sources across steps (so each step sees the
	// previous step's output). We do this by mutating a local map.
	pending := make(map[string][]byte)

	for stepIdx, spec := range specs {
		changes, diffs, err := applyTransformSpecWithOverrides(m, spec, format, pending)
		if err != nil {
			return fmt.Sprintf("step %d: %v", stepIdx+1, err), true, nil
		}

		// Merge into the accumulated pending map.
		for _, c := range changes {
			pending[c.Path] = c.NewSource
		}
		allChanges = mergeChanges(allChanges, changes)
		allDiffs = append(allDiffs, diffs...)
	}

	if len(allChanges) == 0 {
		return "No matches found; no changes made.", false, nil
	}

	h.phase.pending = &PendingChanges{Changes: allChanges, Diffs: allDiffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Batch transform produced changes in %d file(s). Call apply to write.\n\n", len(allChanges))
	for _, d := range allDiffs {
		sb.WriteString(d)
		sb.WriteString("\n")
	}
	return sb.String(), false, nil
}

// applyTransformSpecWithOverrides is like applyTransformSpec but reads from
// the overrides map (accumulated pending sources) for files already modified.
func applyTransformSpecWithOverrides(
	m *model.CodebaseModel,
	spec transformSpec,
	format bool,
	overrides map[string][]byte,
) ([]forest.FileChange, []string, error) {
	var matchSpec *transform.Match
	if spec.RawQuery != "" {
		matchSpec = transform.RawMatch(spec.RawQuery, spec.Capture)
	} else if spec.Kind != "" {
		matchSpec = transform.AbstractMatch(spec.Kind, spec.Name, spec.File)
	} else if spec.TransformFn == "" {
		return nil, nil, fmt.Errorf("provide kind, raw_query, or transform_fn")
	}

	var action *transform.Action
	if spec.TransformFn == "" {
		if spec.Action == "" {
			return nil, nil, fmt.Errorf("action is required for declarative transforms")
		}
		var err error
		action, err = parseAction(spec.Action, spec.Code, spec.Before, spec.After)
		if err != nil {
			return nil, nil, err
		}
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(spec.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("listing files: %w", err)
	}

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			// Use the overridden source if available.
			currentSource := source
			if ov, ok := overrides[acc.Path()]; ok {
				currentSource = ov
			}

			var newSource []byte
			var terr error

			if spec.TransformFn != "" {
				queryStr := ""
				if matchSpec != nil {
					queryStr, terr = transform.ResolveQueryStr(acc.Adapter(), matchSpec)
					if terr != nil {
						return terr
					}
				}
				if queryStr == "" {
					return nil
				}
				newSource, terr = jsengine.RunJSTransform(
					currentSource, tree, queryStr, spec.TransformFn, acc.Path(), acc.Adapter(),
				)
			} else {
				newSource, terr = transform.TransformSource(currentSource, tree, acc.Adapter(), acc.Path(), matchSpec, action)
			}

			if terr != nil {
				return fmt.Errorf("transforming %s: %w", acc.Path(), terr)
			}

			if string(newSource) == string(currentSource) {
				return nil
			}

			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}

			// Diff against the original file (not the step-accumulated source).
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}

	return changes, diffs, nil
}

// mergeChanges merges new changes into accumulated changes. If a file already
// appears in accumulated, its NewSource is updated.
func mergeChanges(accumulated, newChanges []forest.FileChange) []forest.FileChange {
	idx := make(map[string]int, len(accumulated))
	for i, c := range accumulated {
		idx[c.Path] = i
	}
	for _, c := range newChanges {
		if i, ok := idx[c.Path]; ok {
			accumulated[i].NewSource = c.NewSource
		} else {
			idx[c.Path] = len(accumulated)
			accumulated = append(accumulated, c)
		}
	}
	return accumulated
}

// ---- codegen --------------------------------------------------------------

func (h *Handler) handleCodegen(args map[string]any) (string, bool, error) {
	program, err := requireString(args, "program")
	if err != nil {
		return err.Error(), true, nil
	}
	format := optBool(args, "format")
	validate := optBool(args, "validate")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var changes []forest.FileChange
	if m.LSP != nil {
		changes, err = codegen.RunCodegenWithLSP(m.ForestSnapshot(), program, m.LSP, m.Root)
	} else {
		changes, err = codegen.RunCodegen(m.ForestSnapshot(), program)
	}
	if err != nil {
		return fmt.Sprintf("codegen: %v", err), true, nil
	}

	if len(changes) == 0 {
		return "Codegen produced no changes.", false, nil
	}

	var warnings []string
	if validate {
		parseErrs := codegen.ValidateChanges(changes)
		structErrs := codegen.StructuralChecks(m.ForestSnapshot(), changes)
		warnings = append(parseErrs, structErrs...)
	}

	if format {
		for i, c := range changes {
			ext := filepath.Ext(c.Path)
			if ext == "" {
				continue
			}
			// Reuse the existing file's adapter if possible.
			for _, file := range m.ForestSnapshot().Files {
				if file.Path == c.Path {
					formatted, _ := rewrite.FormatSource(file.Adapter, c.NewSource)
					changes[i].NewSource = formatted
					break
				}
			}
		}
	}

	var diffs []string
	for _, c := range changes {
		diffs = append(diffs, rewrite.UnifiedDiff(c.Path, c.Original, c.NewSource))
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Codegen produced changes in %d file(s). Call apply to write.\n", len(changes))
	if len(warnings) > 0 {
		sb.WriteString("\nWarnings:\n")
		for _, w := range warnings {
			fmt.Fprintf(&sb, "  %s\n", w)
		}
	}
	sb.WriteString("\n")
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- apply ----------------------------------------------------------------

func (h *Handler) handleApply(args map[string]any) (string, bool, error) {
	confirm := optBool(args, "confirm")

	h.mu.Lock()
	defer h.mu.Unlock()

	// A closed or unbound handler has no phase, so no preview to apply.
	p := h.phase
	if p == nil || p.pending == nil || (len(p.pending.Changes) == 0 && len(p.pending.Renames) == 0) {
		return "No pending changes to apply.", false, nil
	}

	totalPending := len(p.pending.Changes) + len(p.pending.Renames)
	if !confirm {
		return fmt.Sprintf("Pending %d change(s). Set confirm=true to apply.", totalPending), false, nil
	}

	refusal, gateNotes := parseGate(p.model.Root, p.pending.Changes)
	if refusal != "" {
		return refusal, true, nil
	}

	// Serialise the whole apply against sibling sessions sharing this model.
	p.model.LockApply()
	defer p.model.UnlockApply()

	// Each apply's undo record supersedes the previous one; drop any stale
	// manifest up front so a rename-only apply (which produces no content
	// backups) can't leave an earlier apply's manifest wired to undo.
	p.lastBackups = nil

	if len(p.pending.Changes) > 0 {
		manifest, err := forest.ApplyWithBackup(p.model.Root, p.pending.Changes)
		if err != nil {
			return fmt.Sprintf("applying changes: %v", err), true, nil
		}
		// Record the undo manifest immediately — before the rename loop below,
		// which can fail — so a rename failure still leaves undo able to revert
		// the content changes already written to disk.
		p.lastBackups = &LastBackups{Manifest: manifest}
	}

	// Perform file renames.
	for _, r := range p.pending.Renames {
		if err := os.MkdirAll(filepath.Dir(r.To), 0o755); err != nil {
			return fmt.Sprintf("creating directory for %s: %v", r.To, err), true, nil
		}
		if err := os.Rename(r.From, r.To); err != nil {
			return fmt.Sprintf("renaming %s -> %s: %v", r.From, r.To, err), true, nil
		}
	}

	// Re-parse changed files synchronously so the next preview in this
	// session sees the just-written content instead of racing the watcher.
	var changedPaths []string
	for _, c := range p.pending.Changes {
		changedPaths = append(changedPaths, c.Path)
	}
	for _, r := range p.pending.Renames {
		changedPaths = append(changedPaths, r.From, r.To)
	}

	applied := totalPending
	p.pending = nil

	if len(changedPaths) > 0 {
		if err := p.model.ReindexNow(changedPaths); err != nil {
			return fmt.Sprintf("Applied %d change(s) and created backups, but refreshing the index failed: %v", applied, err), true, nil
		}
	}

	msg := fmt.Sprintf("Applied %d change(s). Backups created. Call undo to revert.", applied)
	if len(gateNotes) > 0 {
		msg += "\n" + strings.Join(gateNotes, "\n")
	}
	return msg, false, nil
}

// ---- undo -----------------------------------------------------------------

func (h *Handler) handleUndo(_ map[string]any) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	p := h.phase
	if p == nil || p.lastBackups == nil || p.lastBackups.Manifest == nil || len(p.lastBackups.Manifest.Entries) == 0 {
		return "No backups available to restore.", false, nil
	}

	restored, err := forest.UndoFromBackups(p.lastBackups.Manifest)
	if err != nil {
		return fmt.Sprintf("undoing changes: %v", err), true, nil
	}

	p.lastBackups = nil
	return fmt.Sprintf("Restored %d file(s) from backup.", restored), false, nil
}

// ---- teach_recipe ---------------------------------------------------------

func (h *Handler) handleTeachRecipe(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	description := optString(args, "description")
	paramsJSON := optString(args, "params")
	stepsJSON, err := requireString(args, "steps")
	if err != nil {
		return err.Error(), true, nil
	}

	var params []string
	if paramsJSON != "" {
		if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
			return fmt.Sprintf("parsing params JSON: %v", err), true, nil
		}
	}

	// Validate steps JSON.
	if !json.Valid([]byte(stepsJSON)) {
		return "steps is not valid JSON", true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if err := m.SaveRecipe(name, description, params, []byte(stepsJSON)); err != nil {
		return fmt.Sprintf("saving recipe: %v", err), true, nil
	}

	return fmt.Sprintf("Recipe %q saved.", name), false, nil
}

// ---- instantiate ----------------------------------------------------------

func (h *Handler) handleInstantiate(args map[string]any) (string, bool, error) {
	recipeName, err := requireString(args, "recipe")
	if err != nil {
		return err.Error(), true, nil
	}
	paramsJSON := optString(args, "params")
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	var params map[string]string
	if paramsJSON != "" {
		if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
			return fmt.Sprintf("parsing params JSON: %v", err), true, nil
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	recipe, err := m.LoadRecipe(recipeName)
	if err != nil {
		return fmt.Sprintf("loading recipe %q: %v", recipeName, err), true, nil
	}

	// Unmarshal the steps.
	var steps []json.RawMessage
	if err := json.Unmarshal(recipe.Steps, &steps); err != nil {
		return fmt.Sprintf("parsing recipe steps: %v", err), true, nil
	}

	// Substitute parameters in each step.
	var specs []transformSpec
	for i, stepRaw := range steps {
		// First substitute $param_name placeholders in the JSON text.
		stepStr := string(stepRaw)
		for pname, pval := range params {
			stepStr = strings.ReplaceAll(stepStr, "$"+pname, pval)
		}

		var spec transformSpec
		if err := json.Unmarshal([]byte(stepStr), &spec); err != nil {
			return fmt.Sprintf("parsing step %d: %v", i+1, err), true, nil
		}
		if pathFilter != "" && spec.Path == "" {
			spec.Path = pathFilter
		}
		specs = append(specs, spec)
	}

	pending := make(map[string][]byte)
	var allChanges []forest.FileChange
	var allDiffs []string

	for stepIdx, spec := range specs {
		changes, diffs, err := applyTransformSpecWithOverrides(m, spec, format, pending)
		if err != nil {
			return fmt.Sprintf("step %d: %v", stepIdx+1, err), true, nil
		}
		for _, c := range changes {
			pending[c.Path] = c.NewSource
		}
		allChanges = mergeChanges(allChanges, changes)
		allDiffs = append(allDiffs, diffs...)
	}

	if len(allChanges) == 0 {
		return "Recipe produced no changes.", false, nil
	}

	h.phase.pending = &PendingChanges{Changes: allChanges, Diffs: allDiffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Recipe %q produced changes in %d file(s). Call apply to write.\n\n", recipeName, len(allChanges))
	for _, d := range allDiffs {
		sb.WriteString(d)
		sb.WriteString("\n")
	}
	return sb.String(), false, nil
}

// ---- list_recipes ---------------------------------------------------------

func (h *Handler) handleListRecipes(_ map[string]any) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	recipes, err := m.ListRecipes()
	if err != nil {
		return fmt.Sprintf("listing recipes: %v", err), true, nil
	}

	if len(recipes) == 0 {
		return "No recipes saved.", false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d recipe(s):\n", len(recipes))
	for _, r := range recipes {
		fmt.Fprintf(&sb, "  %s", r.Name)
		if r.Description != "" {
			fmt.Fprintf(&sb, " — %s", r.Description)
		}
		if len(r.Params) > 0 {
			fmt.Fprintf(&sb, " [params: %s]", strings.Join(r.Params, ", "))
		}
		sb.WriteString("\n")
	}
	return sb.String(), false, nil
}

// ---- teach_convention -----------------------------------------------------

func (h *Handler) handleTeachConvention(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	description := optString(args, "description")
	checkProgram, err := requireString(args, "check_program")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if err := m.SaveConvention(name, description, checkProgram); err != nil {
		return fmt.Sprintf("saving convention: %v", err), true, nil
	}

	return fmt.Sprintf("Convention %q saved.", name), false, nil
}

// ---- check_conventions ----------------------------------------------------

func (h *Handler) handleCheckConventions(args map[string]any) (string, bool, error) {
	pathFilter := optString(args, "path")
	format := optString(args, "format")
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return fmt.Sprintf("invalid format %q (want \"text\" or \"json\")", format), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	conventions, err := m.ListConventions()
	if err != nil {
		return fmt.Sprintf("listing conventions: %v", err), true, nil
	}

	if len(conventions) == 0 {
		if format == "json" {
			return "[]", false, nil
		}
		return "No conventions defined.", false, nil
	}

	// Build a filtered forest view if a path filter is given.
	f := m.ForestSnapshot()
	if pathFilter != "" {
		var filtered []*forest.ParsedFile
		for _, file := range f.Files {
			if strings.Contains(file.Path, pathFilter) {
				filtered = append(filtered, file)
			}
		}
		f = &forest.Forest{Files: filtered}
	}

	type convResult struct {
		name        string
		err         error
		structured  []Violation
		legacyTexts []string // populated only for plain-string violations to preserve prose output
	}
	results := make([]convResult, 0, len(conventions))

	for _, conv := range conventions {
		violations, err := codegen.RunConventionCheck(f, conv.CheckProgram)
		if err != nil {
			results = append(results, convResult{name: conv.Name, err: err})
			continue
		}
		var structured []Violation
		var legacy []string
		for _, v := range violations {
			structured = append(structured, conventionViolationToStructured(conv.Name, v))
			if isPlainStringViolation(v) {
				legacy = append(legacy, v.Message)
			}
		}
		results = append(results, convResult{name: conv.Name, structured: structured, legacyTexts: legacy})
	}

	if format == "json" {
		var allViolations []Violation
		for _, r := range results {
			allViolations = append(allViolations, r.structured...)
		}
		out, err := json.MarshalIndent(allViolations, "", "  ")
		if err != nil {
			return fmt.Sprintf("marshalling: %v", err), true, nil
		}
		return string(out), false, nil
	}

	var sb strings.Builder
	totalViolations := 0
	for _, r := range results {
		if r.err != nil {
			fmt.Fprintf(&sb, "Convention %q: error: %v\n", r.name, r.err)
			continue
		}
		if len(r.structured) == 0 {
			fmt.Fprintf(&sb, "Convention %q: OK\n", r.name)
			continue
		}
		fmt.Fprintf(&sb, "Convention %q: %d violation(s):\n", r.name, len(r.structured))
		// Preserve legacy prose for plain-string returns; render structured
		// returns as `file:line: message`.
		legacyIdx := 0
		for _, v := range r.structured {
			if v.File == "" && v.Line == 0 && legacyIdx < len(r.legacyTexts) {
				fmt.Fprintf(&sb, "  %s\n", r.legacyTexts[legacyIdx])
				legacyIdx++
			} else {
				fmt.Fprintf(&sb, "  %s\n", formatViolationLine(v))
			}
			totalViolations++
		}
	}

	if totalViolations > 0 {
		fmt.Fprintf(&sb, "\n%d total violation(s).\n", totalViolations)
	} else {
		sb.WriteString("\nAll conventions satisfied.\n")
	}

	return sb.String(), false, nil
}

// conventionViolationToStructured maps a codegen.ConventionViolation
// (returned by the JS check program) into the canonical mcp.Violation shape.
// Plain-string returns become Violations with only Message populated.
func conventionViolationToStructured(convName string, v codegen.ConventionViolation) Violation {
	severity := v.Severity
	if severity == "" {
		severity = "error"
	}
	rule := v.Rule
	if rule == "" {
		rule = convName
	}
	return Violation{
		Source:       "convention:" + convName,
		File:         v.File,
		Line:         v.Line,
		Column:       v.Column,
		Severity:     severity,
		Rule:         rule,
		Message:      v.Message,
		Snippet:      v.Snippet,
		SuggestedFix: v.SuggestedFix,
	}
}

// isPlainStringViolation reports whether the JS program returned just a
// string for this violation (vs. a structured object). Used to keep the
// existing prose-only output bytewise unchanged for the legacy case.
func isPlainStringViolation(v codegen.ConventionViolation) bool {
	return v.File == "" && v.Line == 0 && v.Column == 0 && v.Severity == "" && v.Rule == "" &&
		v.Snippet == "" && v.SuggestedFix == "" && v.Message != ""
}

// formatViolationLine renders a structured violation as
// "file:line:col: message" (omitting empty parts).
func formatViolationLine(v Violation) string {
	switch {
	case v.File != "" && v.Line > 0 && v.Column > 0:
		return fmt.Sprintf("%s:%d:%d: %s", v.File, v.Line, v.Column, v.Message)
	case v.File != "" && v.Line > 0:
		return fmt.Sprintf("%s:%d: %s", v.File, v.Line, v.Message)
	case v.File != "":
		return fmt.Sprintf("%s: %s", v.File, v.Message)
	default:
		return v.Message
	}
}

// ---- list_conventions -----------------------------------------------------

func (h *Handler) handleListConventions(_ map[string]any) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	conventions, err := m.ListConventions()
	if err != nil {
		return fmt.Sprintf("listing conventions: %v", err), true, nil
	}

	if len(conventions) == 0 {
		return "No conventions saved.", false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d convention(s):\n", len(conventions))
	for _, c := range conventions {
		fmt.Fprintf(&sb, "  %s", c.Name)
		if c.Description != "" {
			fmt.Fprintf(&sb, " — %s", c.Description)
		}
		sb.WriteString("\n")
	}
	return sb.String(), false, nil
}

// ---- languages ------------------------------------------------------------

// handleLanguages implements the languages MCP tool — list or detail language
// capability cards so agents see caveats without reading the agents guide.
func (h *Handler) handleLanguages(args map[string]any) (string, bool, error) {
	format, _ := args["format"].(string)
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return fmt.Sprintf("invalid format %q (want \"text\" or \"json\")", format), true, nil
	}

	langKey, _ := args["language"].(string)
	langKey = strings.TrimSpace(langKey)

	if langKey != "" {
		info := adapters.LookupLanguage(langKey)
		if info == nil {
			return fmt.Sprintf("unknown language %q — call languages with no argument to list supported ids", langKey), true, nil
		}
		if format == "json" {
			b, err := json.MarshalIndent(info, "", "  ")
			if err != nil {
				return fmt.Sprintf("marshalling language info: %v", err), true, nil
			}
			return string(b), false, nil
		}
		return formatLanguageDetail(info), false, nil
	}

	all := adapters.AllLanguages()
	if format == "json" {
		b, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return fmt.Sprintf("marshalling languages: %v", err), true, nil
		}
		return string(b), false, nil
	}
	return formatLanguageList(all), false, nil
}

func formatLanguageList(all []adapters.LanguageInfo) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Supported languages (%d). Call languages(language=<id>) for full capability cards and caveats.\n\n", len(all))
	for _, info := range all {
		caps := languageCapSummary(info)
		note := ""
		if len(info.Notes) > 0 {
			note = " — " + info.Notes[0]
		}
		fmt.Fprintf(&sb, "  %-12s  ext=%-20s  %s%s\n",
			info.ID, strings.Join(info.Extensions, ","), caps, note)
	}
	return sb.String()
}

func formatLanguageDetail(info *adapters.LanguageInfo) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%s)\n", info.Name, info.ID)
	fmt.Fprintf(&sb, "  extensions:      %s\n", strings.Join(info.Extensions, ", "))
	fmt.Fprintf(&sb, "  parse:           %v\n", info.Parse)
	fmt.Fprintf(&sb, "  find_symbol:     %v\n", info.FindSymbol)
	fmt.Fprintf(&sb, "  rename:          %v\n", info.Rename)
	fmt.Fprintf(&sb, "  add_field:       %v\n", info.AddField)
	fmt.Fprintf(&sb, "  import_rewrite:  %v\n", info.ImportRewrite)
	fmt.Fprintf(&sb, "  ast_merge:       %s\n", info.ASTMerge)
	if len(info.Formatter) > 0 {
		fmt.Fprintf(&sb, "  formatter:       %s\n", strings.Join(info.Formatter, " "))
	} else {
		sb.WriteString("  formatter:       (none)\n")
	}
	if len(info.LSP) > 0 {
		fmt.Fprintf(&sb, "  lsp:             %s\n", strings.Join(info.LSP, " "))
	} else {
		sb.WriteString("  lsp:             (none)\n")
	}
	if len(info.Notes) > 0 {
		sb.WriteString("  notes:\n")
		for _, n := range info.Notes {
			fmt.Fprintf(&sb, "    - %s\n", n)
		}
	}
	return sb.String()
}

func languageCapSummary(info adapters.LanguageInfo) string {
	var parts []string
	if info.Parse {
		parts = append(parts, "parse")
	}
	if info.FindSymbol {
		parts = append(parts, "find_symbol")
	}
	if info.Rename {
		parts = append(parts, "rename")
	}
	if info.AddField {
		parts = append(parts, "add_field")
	}
	if info.ImportRewrite {
		parts = append(parts, "import_rewrite")
	}
	parts = append(parts, "merge="+info.ASTMerge)
	return strings.Join(parts, ",")
}

// ---- get_agent_prompt -----------------------------------------------------

func (h *Handler) handleGetAgentPrompt(_ map[string]any) (string, bool, error) {
	// Prefer the embedded guide (always available in release binaries).
	if embeddedAgentsGuide != "" {
		return embeddedAgentsGuide, false, nil
	}

	// Fall back to reading from disk (development).
	for _, candidate := range agentsGuideSearchPaths() {
		data, err := os.ReadFile(candidate)
		if err == nil {
			return string(data), false, nil
		}
	}

	return "Sawmill: AST-level multi-language code transformations via MCP. Call parse <path> first.", false, nil
}

// agentsGuideSearchPaths returns candidate paths for agents-guide.md.
func agentsGuideSearchPaths() []string {
	exe, _ := os.Executable()
	var paths []string
	if exe != "" {
		paths = append(paths, filepath.Join(filepath.Dir(exe), "agents-guide.md"))
		// Walk up a few levels (useful during development).
		dir := filepath.Dir(exe)
		for range 5 {
			paths = append(paths, filepath.Join(dir, "agents-guide.md"))
			dir = filepath.Dir(dir)
		}
	}
	paths = append(paths, "agents-guide.md")
	return paths
}

// ---- teach_by_example -----------------------------------------------------

func (h *Handler) handleTeachByExample(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	description := optString(args, "description")
	exem, err := requireString(args, "exemplar")
	if err != nil {
		return err.Error(), true, nil
	}
	parametersJSON, err := requireString(args, "parameters")
	if err != nil {
		return err.Error(), true, nil
	}
	alsoAffectsJSON := optString(args, "also_affects")

	var params map[string]string
	if err := json.Unmarshal([]byte(parametersJSON), &params); err != nil {
		return fmt.Sprintf("parsing parameters JSON: %v", err), true, nil
	}

	template := exemplar.Templatize(exem, params)

	var alsoAffects []string
	if alsoAffectsJSON != "" {
		if err := json.Unmarshal([]byte(alsoAffectsJSON), &alsoAffects); err != nil {
			return fmt.Sprintf("parsing also_affects JSON: %v", err), true, nil
		}
	}

	// Build a simple recipe with one replace step using the template.
	paramNames := make([]string, 0, len(params))
	for pname := range params {
		paramNames = append(paramNames, pname)
	}

	// The recipe step is a raw replace transform on the exemplar content.
	step := map[string]any{
		"raw_query": fmt.Sprintf("(source_file) @root"),
		"capture":   "root",
		"action":    "replace",
		"code":      template,
	}
	stepsData, err := json.Marshal([]any{step})
	if err != nil {
		return fmt.Sprintf("marshalling steps: %v", err), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if err := m.SaveRecipe(name, description, paramNames, stepsData); err != nil {
		return fmt.Sprintf("saving recipe: %v", err), true, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Template extracted and saved as recipe %q.\n", name)
	fmt.Fprintf(&sb, "Parameters: %s\n", strings.Join(paramNames, ", "))
	fmt.Fprintf(&sb, "Template:\n%s\n", template)
	if len(alsoAffects) > 0 {
		fmt.Fprintf(&sb, "Also affects: %s\n", strings.Join(alsoAffects, ", "))
	}
	return sb.String(), false, nil
}

// ---- add_parameter --------------------------------------------------------

func (h *Handler) handleAddParameter(args map[string]any) (string, bool, error) {
	funcName, err := requireString(args, "function")
	if err != nil {
		return err.Error(), true, nil
	}
	paramName, err := requireString(args, "param_name")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	paramType := optString(args, "param_type")
	defaultValue := optString(args, "default_value")
	position := optString(args, "position")
	format := optBool(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	// Go: the declaration and every call site, resolved by gopls.
	decls, err := findGoDecls(m, funcName, pathFilter)
	if err != nil {
		return fmt.Sprintf("finding %q: %v", funcName, err), true, nil
	}
	var funcs []goDecl
	for _, d := range decls {
		if d.Kind == "func" || d.Kind == "method" {
			funcs = append(funcs, d)
		}
	}
	if len(funcs) > 1 {
		return fmt.Sprintf("%q names %d Go functions; qualify it (pkg.Name or Type.Method) or narrow path:\n%s",
			funcName, len(funcs), describeGoDecls(m.Root, funcs)), true, nil
	}
	if len(funcs) == 1 {
		d := funcs[0]
		if paramType == "" {
			return "param_type is required for Go", true, nil
		}
		if defaultValue == "" {
			return "default_value is required for Go: Go has no default parameters, so default_value is the argument written at every call site", true, nil
		}
		changes, calls, notCalls, err := goAddParameterChanges(m, d, paramName, paramType, defaultValue, position)
		if err != nil {
			return fmt.Sprintf("add_parameter %s: %v", d.Qualified(), err), true, nil
		}
		var diffs []string
		for i := range changes {
			if format {
				changes[i].NewSource, _ = rewrite.FormatSource(adapters.ForExtension("go"), changes[i].NewSource)
			}
			diffs = append(diffs, rewrite.UnifiedDiff(changes[i].Path, changes[i].Original, changes[i].NewSource))
		}
		h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Added parameter %s %s to %s and passed %s at %d call site(s) in %d file(s). Call apply to write.\n",
			paramName, paramType, d.Qualified(), defaultValue, calls, len(changes))
		if len(notCalls) > 0 {
			fmt.Fprintf(&sb, "WARNING: %d reference(s) are not calls and were not changed; they will not compile until updated by hand:\n", len(notCalls))
			for _, nc := range notCalls {
				fmt.Fprintf(&sb, "  %s\n", nc)
			}
		}
		sb.WriteString("\n")
		h.writeDiffs(&sb, args, diffs)
		return sb.String(), false, nil
	}

	// Other languages: the declaration only. A language with default
	// parameters takes default_value in the signature; one without (Rust,
	// Java, C) needs its call sites updated by hand.
	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	for _, acc := range accessors {
		if isGoPath(acc.Path()) {
			continue
		}
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			paramText := buildParamText(acc.Adapter(), paramName, ptr(paramType), ptr(defaultValue))
			newSource, perr := addParamInSource(source, tree, acc.Adapter(), funcName, paramText, position)
			if perr != nil {
				return perr
			}
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("adding param to %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		if strings.ContainsAny(funcName, ".:") {
			return fmt.Sprintf("Function %q not found. Qualified names resolve only for Go; for other languages pass the bare name and narrow with path.", funcName), false, nil
		}
		return fmt.Sprintf("Function %q not found.", funcName), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Added parameter %q to %q in %d file(s) (declaration only; call sites are updated for Go). Call apply to write.\n\n", paramName, funcName, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- remove_parameter -----------------------------------------------------

func (h *Handler) handleRemoveParameter(args map[string]any) (string, bool, error) {
	funcName, err := requireString(args, "function")
	if err != nil {
		return err.Error(), true, nil
	}
	paramName, err := requireString(args, "param_name")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			newSource, rerr := removeParamInSource(source, tree, acc.Adapter(), funcName, paramName)
			if rerr != nil {
				return rerr
			}
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("removing param from %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return fmt.Sprintf("Parameter %q not found in function %q.", paramName, funcName), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Removed parameter %q from %q in %d file(s). Call apply to write.\n\n", paramName, funcName, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- rename_file ----------------------------------------------------------

func (h *Handler) handleRenameFile(args map[string]any) (string, bool, error) {
	from, err := requireString(args, "from")
	if err != nil {
		return err.Error(), true, nil
	}
	to, err := requireString(args, "to")
	if err != nil {
		return err.Error(), true, nil
	}
	format := optBool(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	root := m.Root
	absFrom := filepath.Join(root, from)
	absTo := filepath.Join(root, to)

	// Confine the destination to the project root. filepath.Join cleans a
	// leading "/" away (so an absolute `to` lands inside root), but a `to`
	// containing ".." can still escape — and the rename runs outside the
	// backup machinery, so an escaped destination overwrites an arbitrary file
	// with no way to undo it. Reject anything that resolves outside root.
	rel, relErr := filepath.Rel(root, absTo)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Sprintf("destination %q escapes the project root", to), true, nil
	}
	// Refuse to clobber an existing file: the rename is a bare os.Rename that
	// is not backed up, so an overwrite would be unrecoverable data loss.
	if _, err := os.Stat(absTo); err == nil {
		return fmt.Sprintf("destination %q already exists; refusing to overwrite", to), true, nil
	}

	// Verify the source file exists among tracked files.
	allAccessors, err := m.FileAccessors("")
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}
	var found bool
	for _, acc := range allAccessors {
		if acc.Path() == absFrom {
			found = true
			break
		}
	}
	if !found {
		return fmt.Sprintf("File %q not found in parsed codebase.", from), true, nil
	}

	var changes []forest.FileChange
	var diffs []string

	// Scan all files for imports that resolve to absFrom.
	for _, acc := range allAccessors {
		importQuery := acc.Adapter().ImportQuery()
		if importQuery == "" {
			continue
		}

		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			query, qErr := tree_sitter.NewQuery(acc.Adapter().Language(), importQuery)
			if qErr != nil {
				return nil
			}

			// Find the @name capture index.
			nameIdx := uint32(0)
			nameFound := false
			for i, name := range query.CaptureNames() {
				if name == "name" {
					nameIdx = uint32(i)
					nameFound = true
					break
				}
			}
			if !nameFound {
				query.Close()
				return nil
			}

			cursor := tree_sitter.NewQueryCursor()
			matches := cursor.Matches(query, tree.RootNode(), source)

			var edits []rewrite.Edit
			for match := matches.Next(); match != nil; match = matches.Next() {
				for _, capture := range match.Captures {
					if capture.Index != nameIdx {
						continue
					}
					node := capture.Node
					importText := string(source[node.StartByte():node.EndByte()])

					resolved := acc.Adapter().ResolveImportPath(importText, acc.Path(), root)
					if resolved == "" {
						continue
					}

					absResolved := resolved
					if !filepath.IsAbs(resolved) {
						absResolved = filepath.Join(root, resolved)
					}

					if absResolved != absFrom {
						continue
					}

					newImport := acc.Adapter().BuildImportPath(absTo, acc.Path(), root)
					if newImport == "" {
						continue
					}

					edits = append(edits, rewrite.Edit{
						Start:       node.StartByte(),
						End:         node.EndByte(),
						Replacement: newImport,
					})
				}
			}

			cursor.Close()
			query.Close()

			if len(edits) == 0 {
				return nil
			}

			newSource := rewrite.ApplyEdits(source, edits)

			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}

			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("scanning imports in %s: %v", acc.Path(), err), true, nil
		}
	}

	renames := []FileRename{{From: absFrom, To: absTo}}

	h.phase.pending = &PendingChanges{
		Changes: changes,
		Diffs:   diffs,
		Renames: renames,
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Rename %q → %q", from, to)
	if len(changes) > 0 {
		fmt.Fprintf(&sb, " with import updates in %d file(s)", len(changes))
	}
	sb.WriteString(". Call apply to write changes.\n\n")
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- clone_and_adapt ------------------------------------------------------

func (h *Handler) handleCloneAndAdapt(args map[string]any) (string, bool, error) {
	source, err := requireString(args, "source")
	if err != nil {
		return err.Error(), true, nil
	}
	subsJSON, err := requireString(args, "substitutions")
	if err != nil {
		return err.Error(), true, nil
	}
	targetFile, err := requireString(args, "target_file")
	if err != nil {
		return err.Error(), true, nil
	}
	position := optString(args, "position")
	format := optBool(args, "format")

	if position == "" {
		position = "end"
	}

	// Parse substitutions.
	var subs map[string]string
	if err := json.Unmarshal([]byte(subsJSON), &subs); err != nil {
		return fmt.Sprintf("parsing substitutions JSON: %v", err), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	// Step 1: Extract source text.
	sourceText, err := extractCloneSource(m, source)
	if err != nil {
		return err.Error(), true, nil
	}

	// Step 2: Apply substitutions (longest keys first to avoid partial matches).
	keys := make([]string, 0, len(subs))
	for k := range subs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return len(keys[i]) > len(keys[j])
	})
	clonedText := sourceText
	for _, k := range keys {
		clonedText = strings.ReplaceAll(clonedText, k, subs[k])
	}

	// Step 3: Find target file among tracked files.
	accessors, err := m.FileAccessors("")
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}
	var targetAcc *forest.FileAccessor
	for _, acc := range accessors {
		if acc.Path() == targetFile || strings.HasSuffix(acc.Path(), targetFile) {
			targetAcc = acc
			break
		}
	}
	if targetAcc == nil {
		return fmt.Sprintf("Target file %q not found in the parsed forest.", targetFile), true, nil
	}

	// Step 4+5: Within WithTree, determine insertion point and build new source.
	var changes []forest.FileChange
	var diffs []string

	err = targetAcc.WithTree(func(original []byte, tree *tree_sitter.Tree) error {
		pf := &forest.ParsedFile{
			Path:           targetAcc.Path(),
			OriginalSource: original,
			Tree:           tree,
			Adapter:        targetAcc.Adapter(),
		}
		insertOffset, perr := resolveInsertPosition(pf, position)
		if perr != nil {
			return perr
		}

		var newSource []byte
		prefix := "\n\n"
		suffix := "\n"
		if insertOffset == 0 {
			prefix = ""
			suffix = "\n\n"
		}
		newSource = make([]byte, 0, len(original)+len(clonedText)+4)
		newSource = append(newSource, original[:insertOffset]...)
		newSource = append(newSource, prefix...)
		newSource = append(newSource, clonedText...)
		newSource = append(newSource, suffix...)
		newSource = append(newSource, original[insertOffset:]...)

		if format {
			newSource, _ = rewrite.FormatSource(targetAcc.Adapter(), newSource)
		}

		diff := rewrite.UnifiedDiff(targetAcc.Path(), original, newSource)
		changes = append(changes, forest.FileChange{
			Path:      targetAcc.Path(),
			Original:  original,
			NewSource: newSource,
		})
		diffs = append(diffs, diff)
		return nil
	})
	if err != nil {
		return err.Error(), true, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Cloned and adapted into %s. Call apply to write.\n", targetAcc.Path())
	sb.WriteString("Note: You may need to add imports manually.\n\n")
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// extractCloneSource extracts source text from either a file:line_range spec or
// a symbol name search across tracked files. Returns the extracted text.
func extractCloneSource(m *model.CodebaseModel, source string) (string, error) {
	// Check for file:start-end range syntax.
	if idx := strings.LastIndex(source, ":"); idx > 0 {
		filePart := source[:idx]
		rangePart := source[idx+1:]
		if dashIdx := strings.Index(rangePart, "-"); dashIdx > 0 {
			startLine, err1 := strconv.Atoi(rangePart[:dashIdx])
			endLine, err2 := strconv.Atoi(rangePart[dashIdx+1:])
			if err1 == nil && err2 == nil && startLine > 0 && endLine >= startLine {
				accessors, err := m.FileAccessors("")
				if err != nil {
					return "", fmt.Errorf("listing files: %w", err)
				}
				for _, acc := range accessors {
					if acc.Path() == filePart || strings.HasSuffix(acc.Path(), filePart) {
						src, err := acc.Source()
						if err != nil {
							return "", fmt.Errorf("reading %s: %w", acc.Path(), err)
						}
						lines := strings.Split(string(src), "\n")
						if startLine > len(lines) {
							return "", fmt.Errorf("start line %d exceeds file length %d", startLine, len(lines))
						}
						if endLine > len(lines) {
							endLine = len(lines)
						}
						text := strings.Join(lines[startLine-1:endLine], "\n")
						return text, nil
					}
				}
				return "", fmt.Errorf("file %q not found in the parsed forest", filePart)
			}
		}
	}

	// Treat source as a symbol name — search all files for a matching
	// function or type definition.
	accessors, err := m.FileAccessors("")
	if err != nil {
		return "", fmt.Errorf("listing files: %w", err)
	}
	for _, acc := range accessors {
		var text string
		var found bool
		err := acc.WithTree(func(src []byte, tree *tree_sitter.Tree) error {
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: src,
				Tree:           tree,
				Adapter:        acc.Adapter(),
			}
			text, found = findSymbolNode(pf, source)
			return nil
		})
		if err != nil {
			return "", err
		}
		if found {
			return text, nil
		}
	}

	return "", fmt.Errorf("symbol %q not found in any parsed file", source)
}

// findSymbolNode searches a single file for a function or type definition with
// the given name and returns its full text.
func findSymbolNode(file *forest.ParsedFile, symbolName string) (string, bool) {
	// Try function definitions first, then type definitions.
	for _, queryStr := range []string{
		file.Adapter.FunctionDefQuery(),
		file.Adapter.TypeDefQuery(),
	} {
		if queryStr == "" {
			continue
		}

		lang := file.Adapter.Language()
		query, qErr := tree_sitter.NewQuery(lang, queryStr)
		if qErr != nil {
			continue
		}

		// Find @name and @func/@type_def capture indices.
		nameIdx := -1
		nodeIdx := -1
		for i, n := range query.CaptureNames() {
			switch n {
			case "name":
				nameIdx = i
			case "func":
				nodeIdx = i
			case "type_def":
				nodeIdx = i
			}
		}
		if nameIdx < 0 || nodeIdx < 0 {
			query.Close()
			continue
		}

		cursor := tree_sitter.NewQueryCursor()
		matches := cursor.Matches(query, file.Tree.RootNode(), file.OriginalSource)

		for match := matches.Next(); match != nil; match = matches.Next() {
			var nameNode, wholeNode *tree_sitter.Node
			for i := range match.Captures {
				c := &match.Captures[i]
				if c.Index == uint32(nameIdx) && nameNode == nil {
					nameNode = &c.Node
				}
				if c.Index == uint32(nodeIdx) && wholeNode == nil {
					wholeNode = &c.Node
				}
			}
			if nameNode == nil || wholeNode == nil {
				continue
			}
			name := string(file.OriginalSource[nameNode.StartByte():nameNode.EndByte()])
			if name == symbolName {
				text := string(file.OriginalSource[wholeNode.StartByte():wholeNode.EndByte()])
				cursor.Close()
				query.Close()
				return text, true
			}
		}
		cursor.Close()
		query.Close()
	}
	return "", false
}

// resolveInsertPosition determines the byte offset in the target file where
// cloned text should be inserted.
func resolveInsertPosition(file *forest.ParsedFile, position string) (uint, error) {
	source := file.OriginalSource

	switch {
	case position == "end":
		// Insert before the final newline if present.
		offset := uint(len(source))
		if offset > 0 && source[offset-1] == '\n' {
			offset--
		}
		return offset, nil

	case position == "start":
		// Insert after any leading comments and package/module declarations.
		// Heuristic: find the end of the first non-comment top-level node.
		root := file.Tree.RootNode()
		for i := uint(0); i < root.ChildCount(); i++ {
			child := root.Child(i)
			if child == nil {
				continue
			}
			kind := child.Kind()
			// Skip comments and package/module declarations.
			if strings.Contains(kind, "comment") ||
				kind == "package_clause" || kind == "module" ||
				kind == "package_statement" || kind == "shebang" {
				continue
			}
			// Insert before the first real content node.
			return child.StartByte(), nil
		}
		// If only comments/declarations, insert at end.
		return uint(len(source)), nil

	case strings.HasPrefix(position, "after:"):
		symbolName := strings.TrimPrefix(position, "after:")
		// Find the named symbol and insert after it.
		for _, queryStr := range []string{
			file.Adapter.FunctionDefQuery(),
			file.Adapter.TypeDefQuery(),
		} {
			if queryStr == "" {
				continue
			}

			lang := file.Adapter.Language()
			query, qErr := tree_sitter.NewQuery(lang, queryStr)
			if qErr != nil {
				continue
			}

			nameIdx := -1
			nodeIdx := -1
			for i, n := range query.CaptureNames() {
				switch n {
				case "name":
					nameIdx = i
				case "func", "type_def":
					nodeIdx = i
				}
			}
			if nameIdx < 0 || nodeIdx < 0 {
				query.Close()
				continue
			}

			cursor := tree_sitter.NewQueryCursor()
			matches := cursor.Matches(query, file.Tree.RootNode(), source)

			foundOffset := uint(0)
			found := false
			for match := matches.Next(); match != nil; match = matches.Next() {
				var nameNode, wholeNode *tree_sitter.Node
				for i := range match.Captures {
					c := &match.Captures[i]
					if c.Index == uint32(nameIdx) && nameNode == nil {
						nameNode = &c.Node
					}
					if c.Index == uint32(nodeIdx) && wholeNode == nil {
						wholeNode = &c.Node
					}
				}
				if nameNode == nil || wholeNode == nil {
					continue
				}
				name := string(source[nameNode.StartByte():nameNode.EndByte()])
				if name == symbolName {
					foundOffset = wholeNode.EndByte()
					found = true
					break
				}
			}
			cursor.Close()
			query.Close()
			if found {
				return foundOffset, nil
			}
		}
		return 0, fmt.Errorf("symbol %q not found in target file for after: position", symbolName)

	default:
		return 0, fmt.Errorf("invalid position %q: must be end, start, or after:<symbol_name>", position)
	}
}

// ---- LSP tools --------------------------------------------------------------

// requireInt extracts a required integer argument from the args map.
// JSON numbers arrive as float64.
func requireInt(args map[string]any, key string) (uint32, error) {
	v, ok := args[key]
	if !ok {
		return 0, fmt.Errorf("%s is required", key)
	}
	switch n := v.(type) {
	case float64:
		return uint32(n), nil
	case int:
		return uint32(n), nil
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s: %w", key, err)
		}
		return uint32(i), nil
	default:
		return 0, fmt.Errorf("%s must be a number", key)
	}
}

// getLSPClient returns the LSP client for the given file, or (nil, msg) when
// no LSP is available. The second return is a user-facing message.
func (h *Handler) getLSPClient(m *model.CodebaseModel, file string) (*lspclient.Client, string) {
	ext := strings.TrimPrefix(filepath.Ext(file), ".")
	adapter := adapters.ForExtension(ext)
	if adapter == nil {
		return nil, fmt.Sprintf("No language adapter for .%s files", ext)
	}
	if adapter.LSPCommand() == nil {
		return nil, fmt.Sprintf("No LSP server configured for %s", adapter.LSPLanguageID())
	}
	if m.LSP == nil {
		return nil, "LSP pool not initialized"
	}
	client := m.LSP.Get(adapter, m.Root)
	if client == nil {
		cmd := adapter.LSPCommand()
		return nil, fmt.Sprintf("LSP server %q not available (not installed or failed to start)", cmd[0])
	}
	return client, ""
}

func (h *Handler) handleHover(args map[string]any) (string, bool, error) {
	file, err := requireString(args, "file")
	if err != nil {
		return err.Error(), true, nil
	}
	line, err := requireInt(args, "line")
	if err != nil {
		return err.Error(), true, nil
	}
	col, err := requireInt(args, "column")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	client, msg := h.getLSPClient(m, file)
	if client == nil {
		return msg, false, nil
	}

	text, err := client.Hover(context.Background(), file, line, col)
	if err != nil {
		return fmt.Sprintf("hover: %v", err), true, nil
	}
	if text == "" {
		return "No type information available", false, nil
	}
	return text, false, nil
}

func (h *Handler) handleDefinition(args map[string]any) (string, bool, error) {
	file, err := requireString(args, "file")
	if err != nil {
		return err.Error(), true, nil
	}
	line, err := requireInt(args, "line")
	if err != nil {
		return err.Error(), true, nil
	}
	col, err := requireInt(args, "column")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	client, msg := h.getLSPClient(m, file)
	if client == nil {
		return msg, false, nil
	}

	locs, err := client.Definition(context.Background(), file, line, col)
	if err != nil {
		return fmt.Sprintf("definition: %v", err), true, nil
	}
	if len(locs) == 0 {
		return "No definition found", false, nil
	}
	return formatLocations(locs), false, nil
}

func (h *Handler) handleLspReferences(args map[string]any) (string, bool, error) {
	file, err := requireString(args, "file")
	if err != nil {
		return err.Error(), true, nil
	}
	line, err := requireInt(args, "line")
	if err != nil {
		return err.Error(), true, nil
	}
	col, err := requireInt(args, "column")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	client, msg := h.getLSPClient(m, file)
	if client == nil {
		return msg, false, nil
	}

	locs, err := client.References(context.Background(), file, line, col)
	if err != nil {
		return fmt.Sprintf("references: %v", err), true, nil
	}
	if len(locs) == 0 {
		return "No references found", false, nil
	}
	return formatLocations(locs), false, nil
}

func (h *Handler) handleDiagnostics(args map[string]any) (string, bool, error) {
	file, err := requireString(args, "file")
	if err != nil {
		return err.Error(), true, nil
	}
	format := optString(args, "format")
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return fmt.Sprintf("invalid format %q (want \"text\" or \"json\")", format), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	client, msg := h.getLSPClient(m, file)
	if client == nil {
		if format == "json" {
			return "[]", false, nil
		}
		return msg, false, nil
	}

	diags, err := client.Diagnostics(context.Background(), file)
	if err != nil {
		return fmt.Sprintf("diagnostics: %v", err), true, nil
	}

	if format == "json" {
		// Always return a non-nil slice so consumers see "[]" rather than "null".
		if diags == nil {
			diags = []lspclient.Diagnostic{}
		}
		out, err := json.MarshalIndent(diags, "", "  ")
		if err != nil {
			return fmt.Sprintf("marshalling diagnostics: %v", err), true, nil
		}
		return string(out), false, nil
	}

	if len(diags) == 0 {
		return "No diagnostics", false, nil
	}
	return formatDiagnostics(diags), false, nil
}

// formatLocations formats a slice of Locations as "file:line:col" entries.
func formatLocations(locs []lspclient.Location) string {
	var sb strings.Builder
	for _, l := range locs {
		fmt.Fprintf(&sb, "%s:%d:%d\n", l.File, l.Line, l.Column)
	}
	return sb.String()
}

// formatDiagnostics formats a slice of Diagnostics as
// "file:line:col [severity] [source code] message", omitting empty parts.
func formatDiagnostics(diags []lspclient.Diagnostic) string {
	var sb strings.Builder
	for _, d := range diags {
		fmt.Fprintf(&sb, "%s:%d:%d [%s]", d.File, d.Line, d.Column, d.Severity)
		if d.Source != "" || d.Code != "" {
			sb.WriteString(" [")
			if d.Source != "" {
				sb.WriteString(d.Source)
				if d.Code != "" {
					sb.WriteByte(' ')
				}
			}
			if d.Code != "" {
				sb.WriteString(d.Code)
			}
			sb.WriteByte(']')
		}
		fmt.Fprintf(&sb, " %s\n", d.Message)
	}
	return sb.String()
}

// ---- dependency_usage -------------------------------------------------------

// depSymbolUsage records all usage sites for one imported symbol.
type depSymbolUsage struct {
	Name  string
	Kind  string // "type", "function", "value"
	Sites []depSite
}

// depSite records a single usage location.
type depSite struct {
	File string
	Line uint
}

// depPublicExposure records a symbol from the target package that appears in a
// public signature.
type depPublicExposure struct {
	Symbol  string
	Context string // e.g. "Key[T] uses hash.Hashable"
	File    string
	Line    uint
}

func (h *Handler) handleDependencyUsage(args map[string]any) (string, bool, error) {
	pkg, err := requireString(args, "package")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	// localName is the last path component (e.g. "hash" from "arr-ai/hash").
	localName := pkg
	if idx := strings.LastIndex(pkg, "/"); idx >= 0 {
		localName = pkg[idx+1:]
	}

	// symbolUsage tracks usage per symbol across all files.
	symbolUsage := make(map[string]*depSymbolUsage)
	var exposures []depPublicExposure
	importCount := 0

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	for _, acc := range accessors {
		importQuery := acc.Adapter().ImportQuery()
		if importQuery == "" {
			continue
		}

		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: source,
				Tree:           tree,
				Adapter:        acc.Adapter(),
			}

			// --- Step 1: find imports matching the target package ---
			alias, found := depFindImport(pf, importQuery, pkg, localName)
			if !found {
				return nil
			}

			importCount++

			if alias == "_" {
				return nil
			}

			// --- Step 2: find qualified access (alias.Symbol) ---
			localAlias := alias
			if localAlias == "" {
				localAlias = localName
			}

			if localAlias != "." {
				depCollectQualifiedAccess(pf, localAlias, symbolUsage)
			} else {
				depNoteDirectImport(pf, symbolUsage)
			}

			// --- Step 3: public API exposure ---
			if localAlias != "." && localAlias != "_" {
				depCollectPublicExposure(pf, localAlias, &exposures)
			}
			return nil
		})
		if err != nil {
			return fmt.Sprintf("scanning %s: %v", acc.Path(), err), true, nil
		}
	}

	if importCount == 0 {
		return fmt.Sprintf("Package %q not found in any imported file.", pkg), false, nil
	}

	// --- Format report ---
	var sb strings.Builder
	fmt.Fprintf(&sb, "Package %q used in %d file(s):\n", pkg, importCount)

	// Collect and sort symbols.
	var symbols []*depSymbolUsage
	for _, s := range symbolUsage {
		symbols = append(symbols, s)
	}
	sort.Slice(symbols, func(i, j int) bool {
		if symbols[i].Kind != symbols[j].Kind {
			return symbols[i].Kind < symbols[j].Kind
		}
		return symbols[i].Name < symbols[j].Name
	})

	// Group by kind.
	kindGroups := make(map[string][]*depSymbolUsage)
	for _, s := range symbols {
		kindGroups[s.Kind] = append(kindGroups[s.Kind], s)
	}
	for _, kind := range []string{"type", "function", "value"} {
		group := kindGroups[kind]
		if len(group) == 0 {
			continue
		}
		label := map[string]string{
			"type":     "Types",
			"function": "Functions",
			"value":    "Values",
		}[kind]
		fmt.Fprintf(&sb, "  %s: ", label)
		parts := make([]string, 0, len(group))
		for _, s := range group {
			parts = append(parts, fmt.Sprintf("%s (%d site(s))", s.Name, len(s.Sites)))
		}
		sb.WriteString(strings.Join(parts, ", "))
		sb.WriteString("\n")
	}

	if len(exposures) > 0 {
		sb.WriteString("  Public API exposure:\n")
		for _, e := range exposures {
			fmt.Fprintf(&sb, "    %s (%s:%d)\n", e.Context, e.File, e.Line)
		}
	}

	return sb.String(), false, nil
}

// depFindImport searches the import statements in file for an import of pkg.
// Returns (alias, true) when found, where alias is the local name to use
// (defaultLocal if no explicit alias is present, "." for dot-imports, "_" for
// blank imports).
func depFindImport(
	file *forest.ParsedFile,
	importQuery string,
	pkg string,
	defaultLocal string,
) (alias string, found bool) {
	lang := file.Adapter.Language()
	query, qErr := tree_sitter.NewQuery(lang, importQuery)
	if qErr != nil {
		return "", false
	}
	defer query.Close()

	// Find @name capture index.
	nameIdx := -1
	for i, name := range query.CaptureNames() {
		if name == "name" {
			nameIdx = i
			break
		}
	}
	if nameIdx < 0 {
		return "", false
	}

	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	matches := cursor.Matches(query, file.Tree.RootNode(), file.OriginalSource)
	for match := matches.Next(); match != nil; match = matches.Next() {
		for _, capture := range match.Captures {
			if int(capture.Index) != nameIdx {
				continue
			}
			node := capture.Node
			importText := string(file.OriginalSource[node.StartByte():node.EndByte()])
			stripped := strings.Trim(strings.TrimSpace(importText), `"'`)

			if depMatchesPackage(stripped, pkg) {
				localAlias := depExtractGoAlias(file, node)
				if localAlias == "" {
					localAlias = defaultLocal
				}
				return localAlias, true
			}

			// Python: "from X import Y" — the @name capture in Python's
			// import_statement query may only cover simple imports. Python
			// from-imports are covered by a separate parent node check.
			if depMatchesPythonFromImport(file, node, pkg) {
				return ".", true
			}
		}
	}
	return "", false
}

// depMatchesPackage returns true if the stripped import text refers to pkg.
func depMatchesPackage(stripped, pkg string) bool {
	if stripped == pkg {
		return true
	}
	// Suffix match: "hash" matches "arr-ai/hash" or "github.com/arr-ai/hash".
	if strings.HasSuffix(stripped, "/"+pkg) {
		return true
	}
	return false
}

// depMatchesPythonFromImport detects "from X import Y" by examining the parent
// import_from_statement node for module name matching pkg.
func depMatchesPythonFromImport(file *forest.ParsedFile, nameNode tree_sitter.Node, pkg string) bool {
	parent := nameNode.Parent()
	if parent == nil {
		return false
	}
	if parent.Kind() != "import_from_statement" {
		return false
	}
	text := string(file.OriginalSource[parent.StartByte():parent.EndByte()])
	// Match "from <pkg> import" accounting for dotted-path variants.
	pkgVariants := []string{
		pkg,
		strings.ReplaceAll(pkg, "/", "."),
		strings.ReplaceAll(strings.ReplaceAll(pkg, "/", "."), "-", "_"),
	}
	for _, v := range pkgVariants {
		if strings.HasPrefix(text, "from "+v+" import") {
			return true
		}
	}
	return false
}

// depExtractGoAlias extracts the explicit local alias from a Go import_spec
// node. Returns "" if no explicit alias is present.
func depExtractGoAlias(file *forest.ParsedFile, pathNode tree_sitter.Node) string {
	parent := pathNode.Parent()
	if parent == nil || parent.Kind() != "import_spec" {
		return ""
	}
	if parent.ChildCount() < 2 {
		return ""
	}
	first := parent.Child(0)
	if first == nil {
		return ""
	}
	kind := first.Kind()
	if kind == "package_identifier" || kind == "identifier" || kind == "blank_identifier" || kind == "dot" {
		text := string(file.OriginalSource[first.StartByte():first.EndByte()])
		switch text {
		case ".", "_":
			return text
		default:
			return text
		}
	}
	return ""
}

// depCollectQualifiedAccess finds alias.Symbol patterns in file and records
// them in symbolUsage.
func depCollectQualifiedAccess(
	file *forest.ParsedFile,
	alias string,
	symbolUsage map[string]*depSymbolUsage,
) {
	queryStr := depSelectorQuery(file.Adapter, alias)
	if queryStr == "" {
		return
	}

	lang := file.Adapter.Language()
	query, qErr := tree_sitter.NewQuery(lang, queryStr)
	if qErr != nil {
		return
	}
	defer query.Close()

	// Find @field capture index.
	fieldIdx := -1
	for i, name := range query.CaptureNames() {
		if name == "field" {
			fieldIdx = i
			break
		}
	}
	if fieldIdx < 0 {
		return
	}

	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	matches := cursor.Matches(query, file.Tree.RootNode(), file.OriginalSource)
	for match := matches.Next(); match != nil; match = matches.Next() {
		for _, capture := range match.Captures {
			if int(capture.Index) != fieldIdx {
				continue
			}
			node := capture.Node
			symbolName := string(file.OriginalSource[node.StartByte():node.EndByte()])
			pos := node.StartPosition()
			line := uint(pos.Row) + 1

			su, ok := symbolUsage[symbolName]
			if !ok {
				su = &depSymbolUsage{Name: symbolName, Kind: depInferSymbolKind(symbolName, node)}
				symbolUsage[symbolName] = su
			}
			su.Sites = append(su.Sites, depSite{File: file.Path, Line: line})
		}
	}
}

// depSelectorQuery returns a tree-sitter query that captures the field name in
// alias.Field expressions for the given adapter.
func depSelectorQuery(adapter adapters.LanguageAdapter, alias string) string {
	switch adapter.(type) {
	case *adapters.GoAdapter:
		return fmt.Sprintf(
			`(selector_expression operand: (identifier) @obj field: (_) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.RustAdapter:
		return fmt.Sprintf(
			`[(scoped_identifier path: (identifier) @obj name: (identifier) @field (#eq? @obj %q)) `+
				`(scoped_type_identifier path: (identifier) @obj name: (type_identifier) @field (#eq? @obj %q))]`,
			alias, alias,
		)
	case *adapters.PythonAdapter:
		return fmt.Sprintf(
			`(attribute object: (identifier) @obj attribute: (identifier) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.TypeScriptAdapter:
		return fmt.Sprintf(
			`(member_expression object: (identifier) @obj property: (property_identifier) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.JavaAdapter:
		return fmt.Sprintf(
			`[(field_access object: (identifier) @obj field: (identifier) @field (#eq? @obj %q)) `+
				`(method_invocation object: (identifier) @obj name: (identifier) @field (#eq? @obj %q))]`,
			alias, alias,
		)
	case *adapters.CSharpAdapter:
		return fmt.Sprintf(
			`(member_access_expression expression: (identifier) @obj name: (identifier) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.JavaScriptAdapter:
		return fmt.Sprintf(
			`(member_expression object: (identifier) @obj property: (property_identifier) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.RubyAdapter:
		return fmt.Sprintf(
			`(call receiver: (constant) @obj method: (identifier) @field (#eq? @obj %q))`,
			alias,
		)
	case *adapters.CAdapter:
		return fmt.Sprintf(
			`(field_expression argument: (identifier) @obj field: (field_identifier) @field (#eq? @obj %q))`,
			alias,
		)
	default:
		return ""
	}
}

// depNoteDirectImport records that a file uses a dot-import (Python "from X
// import *" or similar), where symbols cannot be attributed without LSP.
func depNoteDirectImport(file *forest.ParsedFile, symbolUsage map[string]*depSymbolUsage) {
	const dotImportNote = "<dot-import: symbols not attributable without LSP>"
	su, ok := symbolUsage[dotImportNote]
	if !ok {
		su = &depSymbolUsage{Name: dotImportNote, Kind: "value"}
		symbolUsage[dotImportNote] = su
	}
	su.Sites = append(su.Sites, depSite{File: file.Path, Line: 0})
}

// depInferSymbolKind classifies an imported name from how it is used.
// A selector that is the callee of a call is a function even when Go's
// export convention capitalises it (fmt.Println). A remaining capitalised
// name is reported as a type; anything else is a function.
func depInferSymbolKind(name string, field tree_sitter.Node) string {
	if selectorIsCall(field) {
		return "function"
	}
	if len(name) > 0 {
		ch := name[0]
		if ch >= 'A' && ch <= 'Z' {
			return "type"
		}
	}
	return "function"
}

// selectorIsCall reports whether field's selector is the function of a
// call_expression. field is the captured member name, not the call.
func selectorIsCall(field tree_sitter.Node) bool {
	sel := field.Parent()
	if sel == nil {
		return false
	}
	parent := sel.Parent()
	if parent == nil || parent.Kind() != "call_expression" {
		return false
	}
	fn := parent.ChildByFieldName("function")
	if fn == nil {
		return false
	}
	return fn.StartByte() == sel.StartByte() && fn.EndByte() == sel.EndByte()
}

// depCollectPublicExposure scans exported top-level functions/types in file for
// references to alias.Symbol patterns, recording them as public API exposures.
func depCollectPublicExposure(
	file *forest.ParsedFile,
	alias string,
	exposures *[]depPublicExposure,
) {
	for _, queryStr := range []string{
		file.Adapter.FunctionDefQuery(),
		file.Adapter.TypeDefQuery(),
	} {
		if queryStr == "" {
			continue
		}

		lang := file.Adapter.Language()
		query, qErr := tree_sitter.NewQuery(lang, queryStr)
		if qErr != nil {
			continue
		}

		nameIdx := -1
		nodeIdx := -1
		for i, n := range query.CaptureNames() {
			switch n {
			case "name":
				nameIdx = i
			case "func", "type_def":
				nodeIdx = i
			}
		}
		if nameIdx < 0 || nodeIdx < 0 {
			query.Close()
			continue
		}

		cursor := tree_sitter.NewQueryCursor()
		matches := cursor.Matches(query, file.Tree.RootNode(), file.OriginalSource)

		for match := matches.Next(); match != nil; match = matches.Next() {
			var nameNode, wholeNode *tree_sitter.Node
			for i := range match.Captures {
				c := &match.Captures[i]
				if int(c.Index) == nameIdx && nameNode == nil {
					nameNode = &c.Node
				}
				if int(c.Index) == nodeIdx && wholeNode == nil {
					wholeNode = &c.Node
				}
			}
			if nameNode == nil || wholeNode == nil {
				continue
			}

			symName := string(file.OriginalSource[nameNode.StartByte():nameNode.EndByte()])
			if !depIsExported(symName, file.Adapter) {
				continue
			}

			nodeText := string(file.OriginalSource[wholeNode.StartByte():wholeNode.EndByte()])
			pos := nameNode.StartPosition()
			line := uint(pos.Row) + 1

			prefix := alias + "."
			if idx := strings.Index(nodeText, prefix); idx >= 0 {
				rest := nodeText[idx+len(prefix):]
				end := 0
				for end < len(rest) && depIsIdentChar(rest[end]) {
					end++
				}
				if end > 0 {
					refSymbol := rest[:end]
					ctx := fmt.Sprintf("%s uses %s.%s", symName, alias, refSymbol)
					*exposures = append(*exposures, depPublicExposure{
						Symbol:  refSymbol,
						Context: ctx,
						File:    file.Path,
						Line:    line,
					})
				}
			}
		}

		cursor.Close()
		query.Close()
	}
}

// depIsExported returns true when a symbol is considered public/exported.
func depIsExported(name string, adapter adapters.LanguageAdapter) bool {
	if len(name) == 0 {
		return false
	}
	switch adapter.(type) {
	case *adapters.GoAdapter:
		ch := name[0]
		return ch >= 'A' && ch <= 'Z'
	default:
		return !strings.HasPrefix(name, "_")
	}
}

// depIsIdentChar returns true for valid identifier characters.
func depIsIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
}

// ---- add_field --------------------------------------------------------------

func (h *Handler) handleAddField(args map[string]any) (string, bool, error) {
	typeName, err := requireString(args, "type_name")
	if err != nil {
		return err.Error(), true, nil
	}
	fieldName, err := requireString(args, "field_name")
	if err != nil {
		return err.Error(), true, nil
	}
	fieldType, err := requireString(args, "field_type")
	if err != nil {
		return err.Error(), true, nil
	}
	defaultValue, err := requireString(args, "default_value")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: source,
				Tree:           tree,
				Adapter:        acc.Adapter(),
			}
			edits := collectAddFieldEdits(pf, typeName, fieldName, fieldType, defaultValue)
			if len(edits) == 0 {
				return nil
			}
			newSource := rewrite.ApplyEdits(source, edits)
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("adding field to %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return fmt.Sprintf("Type %q not found.", typeName), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Added field %q to %q in %d file(s). Call apply to write.\n\n", fieldName, typeName, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- migrate_type -----------------------------------------------------------

func (h *Handler) handleMigrateType(args map[string]any) (string, bool, error) {
	typeName, err := requireString(args, "type_name")
	if err != nil {
		return err.Error(), true, nil
	}
	rulesJSON, err := requireString(args, "rules")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	rules, err := parseMigrateRules(rulesJSON)
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	var changes []forest.FileChange
	var diffs []string

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: source,
				Tree:           tree,
				Adapter:        acc.Adapter(),
			}
			edits := migrateTypeInFile(pf, typeName, rules)
			if len(edits) == 0 {
				return nil
			}
			newSource := rewrite.ApplyEdits(source, edits)
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			return nil
		})
		if err != nil {
			return fmt.Sprintf("migrating type in %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return fmt.Sprintf("Type %q not found or no rules matched.", typeName), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Migrated type %q in %d file(s). Call apply to write.\n\n", typeName, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- teach_invariant ----------------------------------------------------------

func (h *Handler) handleTeachInvariant(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	description := optString(args, "description")
	ruleJSON, err := requireString(args, "rule")
	if err != nil {
		return err.Error(), true, nil
	}

	// Validate the rule before saving.
	if _, err := ParseInvariantRule(ruleJSON); err != nil {
		return fmt.Sprintf("invalid rule: %v", err), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if err := m.SaveInvariant(name, description, ruleJSON); err != nil {
		return fmt.Sprintf("saving invariant: %v", err), true, nil
	}

	return fmt.Sprintf("Invariant %q saved.", name), false, nil
}

// ---- check_invariants ---------------------------------------------------------

func (h *Handler) handleCheckInvariants(args map[string]any) (string, bool, error) {
	pathFilter := optString(args, "path")
	format := optString(args, "format")
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return fmt.Sprintf("invalid format %q (want \"text\" or \"json\")", format), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	invariants, err := m.ListInvariants()
	if err != nil {
		return fmt.Sprintf("listing invariants: %v", err), true, nil
	}

	if len(invariants) == 0 {
		if format == "json" {
			return "[]", false, nil
		}
		return "No invariants defined.", false, nil
	}

	// Build a filtered forest view if a path filter is given.
	f := m.ForestSnapshot()
	if pathFilter != "" {
		var filtered []*forest.ParsedFile
		for _, file := range f.Files {
			if strings.Contains(file.Path, pathFilter) {
				filtered = append(filtered, file)
			}
		}
		f = &forest.Forest{Files: filtered}
	}

	type invResult struct {
		name       string
		err        error
		structured []Violation
	}
	results := make([]invResult, 0, len(invariants))

	for _, inv := range invariants {
		rule, perr := ParseInvariantRule(inv.RuleJSON)
		if perr != nil {
			results = append(results, invResult{name: inv.Name, err: fmt.Errorf("parse error: %w", perr)})
			continue
		}
		violations, cerr := CheckInvariant(f, inv.Name, rule)
		if cerr != nil {
			results = append(results, invResult{name: inv.Name, err: cerr})
			continue
		}
		results = append(results, invResult{name: inv.Name, structured: violations})
	}

	if format == "json" {
		var allViolations []Violation
		for _, r := range results {
			allViolations = append(allViolations, r.structured...)
		}
		out, err := json.MarshalIndent(allViolations, "", "  ")
		if err != nil {
			return fmt.Sprintf("marshalling: %v", err), true, nil
		}
		return string(out), false, nil
	}

	var sb strings.Builder
	totalViolations := 0
	for _, r := range results {
		if r.err != nil {
			fmt.Fprintf(&sb, "Invariant %q: %v\n", r.name, r.err)
			continue
		}
		if len(r.structured) == 0 {
			fmt.Fprintf(&sb, "Invariant %q: OK\n", r.name)
			continue
		}
		fmt.Fprintf(&sb, "Invariant %q: %d violation(s):\n", r.name, len(r.structured))
		for _, v := range r.structured {
			fmt.Fprintf(&sb, "  %s\n", FormatInvariantViolation(v))
			totalViolations++
		}
	}

	if totalViolations > 0 {
		fmt.Fprintf(&sb, "\n%d total violation(s).\n", totalViolations)
	} else {
		sb.WriteString("\nAll invariants satisfied.\n")
	}

	return sb.String(), false, nil
}

// ---- list_invariants ----------------------------------------------------------

func (h *Handler) handleListInvariants(_ map[string]any) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	invariants, err := m.ListInvariants()
	if err != nil {
		return fmt.Sprintf("listing invariants: %v", err), true, nil
	}

	if len(invariants) == 0 {
		return "No invariants saved.", false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d invariant(s):\n", len(invariants))
	for _, inv := range invariants {
		fmt.Fprintf(&sb, "  %s", inv.Name)
		if inv.Description != "" {
			fmt.Fprintf(&sb, " — %s", inv.Description)
		}
		sb.WriteString("\n")
	}
	return sb.String(), false, nil
}

// ---- delete_invariant ---------------------------------------------------------

func (h *Handler) handleDeleteInvariant(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	deleted, err := m.DeleteInvariant(name)
	if err != nil {
		return fmt.Sprintf("deleting invariant: %v", err), true, nil
	}

	if !deleted {
		return fmt.Sprintf("Invariant %q not found.", name), true, nil
	}

	return fmt.Sprintf("Invariant %q deleted.", name), false, nil
}

// ---- git_log ----------------------------------------------------------------

func (h *Handler) handleGitLog(args map[string]any) (string, bool, error) {
	ref := optString(args, "ref")
	if ref == "" {
		ref = "HEAD"
	}
	limitF, _ := args["limit"].(float64)
	limit := int(limitF)
	if limit <= 0 {
		limit = 20
	}
	pathFilter := optString(args, "path")

	h.mu.Lock()
	m, err := h.requireModel()
	h.mu.Unlock()
	if err != nil {
		return err.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	startSHA, err := repo.Resolve(ref)
	if err != nil {
		return fmt.Sprintf("resolving ref %q: %v", ref, err), true, nil
	}

	type commitEntry struct {
		SHA          string   `json:"sha"`
		ShortSHA     string   `json:"short_sha"`
		Author       string   `json:"author"`
		Email        string   `json:"email"`
		Date         string   `json:"date"`
		Message      string   `json:"message"`
		FilesChanged []string `json:"files_changed"`
	}

	var result []commitEntry
	prevBlobForPath := ""

	walkErr := repo.WalkCommits(startSHA, func(c *gitrepo.Commit) error {
		if err := m.GitIndex.EnsureCommitIndexed(c.SHA); err != nil {
			return fmt.Errorf("indexing commit %s: %w", c.SHA, err)
		}

		// Apply path filter if specified.
		if pathFilter != "" {
			blobSHA, ok, err := store.BlobSHAForFile(c.SHA, pathFilter)
			if err != nil {
				return err
			}
			if !ok {
				return nil // file not in this commit
			}
			if blobSHA == prevBlobForPath {
				return nil // file unchanged since last commit
			}
			prevBlobForPath = blobSHA
		}

		files, err := store.CommitFiles(c.SHA)
		if err != nil {
			return fmt.Errorf("getting files for commit %s: %w", c.SHA, err)
		}
		filePaths := make([]string, len(files))
		for i, f := range files {
			filePaths[i] = f.FilePath
		}

		msg := c.Message
		if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
			msg = msg[:idx]
		}
		msg = strings.TrimSpace(msg)

		sha := c.SHA
		shortSHA := sha
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}

		result = append(result, commitEntry{
			SHA:          sha,
			ShortSHA:     shortSHA,
			Author:       c.Author,
			Email:        c.Email,
			Date:         c.When.UTC().Format("2006-01-02T15:04:05Z"),
			Message:      msg,
			FilesChanged: filePaths,
		})

		if len(result) >= limit {
			return io.EOF
		}
		return nil
	})
	if walkErr != nil {
		return fmt.Sprintf("walking commits: %v", walkErr), true, nil
	}

	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// ---- git_diff_summary -------------------------------------------------------

func (h *Handler) handleGitDiffSummary(args map[string]any) (string, bool, error) {
	base, err := requireString(args, "base")
	if err != nil {
		return err.Error(), true, nil
	}
	head := optString(args, "head")
	if head == "" {
		head = "HEAD"
	}
	pathFilter := optString(args, "path")

	h.mu.Lock()
	m, merr := h.requireModel()
	h.mu.Unlock()
	if merr != nil {
		return merr.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	baseSHA, err := repo.Resolve(base)
	if err != nil {
		return fmt.Sprintf("resolving base ref %q: %v", base, err), true, nil
	}
	headSHA, err := repo.Resolve(head)
	if err != nil {
		return fmt.Sprintf("resolving head ref %q: %v", head, err), true, nil
	}

	if err := m.GitIndex.EnsureCommitIndexed(baseSHA); err != nil {
		return fmt.Sprintf("indexing base commit: %v", err), true, nil
	}
	if err := m.GitIndex.EnsureCommitIndexed(headSHA); err != nil {
		return fmt.Sprintf("indexing head commit: %v", err), true, nil
	}

	baseFiles, err := store.CommitFiles(baseSHA)
	if err != nil {
		return fmt.Sprintf("getting base files: %v", err), true, nil
	}
	headFiles, err := store.CommitFiles(headSHA)
	if err != nil {
		return fmt.Sprintf("getting head files: %v", err), true, nil
	}

	baseMap := make(map[string]string, len(baseFiles))
	for _, f := range baseFiles {
		baseMap[f.FilePath] = f.BlobSHA
	}
	headMap := make(map[string]string, len(headFiles))
	for _, f := range headFiles {
		headMap[f.FilePath] = f.BlobSHA
	}

	type fileDiff struct {
		Path    string     `json:"path"`
		Status  string     `json:"status"`
		Symbols symbolDiff `json:"symbols"`
	}
	type diffResult struct {
		Files []fileDiff `json:"files"`
	}

	// Collect all paths from both commits.
	allPaths := make(map[string]bool)
	for p := range baseMap {
		allPaths[p] = true
	}
	for p := range headMap {
		allPaths[p] = true
	}

	var files []fileDiff
	for path := range allPaths {
		if pathFilter != "" && path != pathFilter {
			continue
		}
		baseBlobSHA, inBase := baseMap[path]
		headBlobSHA, inHead := headMap[path]

		var status string
		switch {
		case inBase && inHead && baseBlobSHA == headBlobSHA:
			continue // unchanged
		case inBase && inHead:
			status = "modified"
		case inHead:
			status = "added"
		default:
			status = "removed"
		}

		var syms symbolDiff
		if status == "modified" {
			baseSymbols, err := symbolsForBlob(store, repo, baseBlobSHA)
			if err != nil {
				return fmt.Sprintf("getting symbols for base blob %s: %v", baseBlobSHA, err), true, nil
			}
			headSymbols, err := symbolsForBlob(store, repo, headBlobSHA)
			if err != nil {
				return fmt.Sprintf("getting symbols for head blob %s: %v", headBlobSHA, err), true, nil
			}
			syms = diffSymbols(baseSymbols, headSymbols)
		} else if status == "added" {
			headSymbols, err := symbolsForBlob(store, repo, headBlobSHA)
			if err != nil {
				return fmt.Sprintf("getting symbols for head blob %s: %v", headBlobSHA, err), true, nil
			}
			names := symbolNames(headSymbols)
			syms = symbolDiff{Added: names, Removed: []string{}, Modified: []string{}}
		} else {
			baseSymbols, err := symbolsForBlob(store, repo, baseBlobSHA)
			if err != nil {
				return fmt.Sprintf("getting symbols for base blob %s: %v", baseBlobSHA, err), true, nil
			}
			names := symbolNames(baseSymbols)
			syms = symbolDiff{Added: []string{}, Removed: names, Modified: []string{}}
		}

		files = append(files, fileDiff{Path: path, Status: status, Symbols: syms})
	}

	// Sort by path for stable output.
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	out, err := json.MarshalIndent(diffResult{Files: files}, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// symbolsForBlob retrieves SymbolInfo for a blob, reading source from git.
func symbolsForBlob(store *gitindex.Store, repo *gitrepo.Repo, blobSHA string) ([]gitindex.SymbolInfo, error) {
	indexed, err := store.IsIndexed(blobSHA)
	if err != nil {
		return nil, err
	}
	if !indexed {
		return nil, nil
	}
	source, err := repo.ReadBlob(blobSHA)
	if err != nil {
		return nil, err
	}
	return store.SymbolNames(blobSHA, source)
}

// symbolNames extracts just the names from a slice of SymbolInfo.
func symbolNames(syms []gitindex.SymbolInfo) []string {
	names := make([]string, len(syms))
	for i, s := range syms {
		names[i] = s.Name
	}
	return names
}

type symbolDiff struct {
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
}

// diffSymbols compares two sets of symbols and returns added/removed/modified lists.
// A symbol is "modified" if its name exists in both sets but at a different byte range.
func diffSymbols(base, head []gitindex.SymbolInfo) symbolDiff {
	type byteRange struct{ start, end int }
	baseMap := make(map[string]byteRange, len(base))
	for _, s := range base {
		baseMap[s.Name] = byteRange{s.StartByte, s.EndByte}
	}
	headMap := make(map[string]byteRange, len(head))
	for _, s := range head {
		headMap[s.Name] = byteRange{s.StartByte, s.EndByte}
	}

	var added, removed, modified []string
	for name, hr := range headMap {
		br, inBase := baseMap[name]
		if !inBase {
			added = append(added, name)
		} else if br != hr {
			modified = append(modified, name)
		}
	}
	for name := range baseMap {
		if _, inHead := headMap[name]; !inHead {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(modified)
	return symbolDiff{
		Added:    nullSafeStringSlice(added),
		Removed:  nullSafeStringSlice(removed),
		Modified: nullSafeStringSlice(modified),
	}
}

func nullSafeStringSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- git_blame_symbol -------------------------------------------------------

type blameCommit struct {
	SHA     string `json:"sha"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	Message string `json:"message"`
}

type blameResult struct {
	Symbol               string       `json:"symbol"`
	Path                 string       `json:"path"`
	Introduced           *blameCommit `json:"introduced,omitempty"`
	LastModified         *blameCommit `json:"last_modified,omitempty"`
	BodyLastModified     *blameCommit `json:"body_last_modified,omitempty"`
	SignatureLastChanged *blameCommit `json:"signature_last_changed,omitempty"`
}

func (h *Handler) handleGitBlameSymbol(args map[string]any) (string, bool, error) {
	filePath, err := requireString(args, "path")
	if err != nil {
		return err.Error(), true, nil
	}
	symbolName, err := requireString(args, "symbol")
	if err != nil {
		return err.Error(), true, nil
	}
	ref := optString(args, "ref")
	if ref == "" {
		ref = "HEAD"
	}

	h.mu.Lock()
	m, merr := h.requireModel()
	h.mu.Unlock()
	if merr != nil {
		return merr.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	startSHA, err := repo.Resolve(ref)
	if err != nil {
		return fmt.Sprintf("resolving ref %q: %v", ref, err), true, nil
	}

	makeRef := func(c *gitrepo.Commit) *blameCommit {
		msg := c.Message
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return &blameCommit{
			SHA:     c.SHA,
			Author:  c.Author,
			Date:    c.When.UTC().Format("2006-01-02T15:04:05Z"),
			Message: strings.TrimSpace(msg),
		}
	}

	var introduced, lastModified, bodyLastModified, sigLastChanged *blameCommit
	var newestDecl, newestBody, newestSig string
	var lastModFound, bodyModFound, sigChangeFound bool
	var prevWithSymbol *blameCommit
	var prevBlobSHA string
	var symbolKind string

	walkErr := repo.WalkCommits(startSHA, func(c *gitrepo.Commit) error {
		if err := m.GitIndex.EnsureCommitIndexed(c.SHA); err != nil {
			return fmt.Errorf("indexing commit %s: %w", c.SHA, err)
		}

		blobSHA, ok, err := store.BlobSHAForFile(c.SHA, filePath)
		if err != nil {
			return err
		}
		if !ok {
			// File didn't exist at this commit — past the file's introduction.
			return io.EOF
		}

		// Same blob as the more-recent commit means same symbol content;
		// just push introduced back.
		if blobSHA == prevBlobSHA && prevWithSymbol != nil {
			introduced = makeRef(c)
			prevWithSymbol = introduced
			return nil
		}

		source, err := repo.ReadBlob(blobSHA)
		if err != nil {
			return err
		}
		syms, err := store.SymbolNames(blobSHA, source)
		if err != nil {
			return err
		}

		var sym *gitindex.SymbolInfo
		for i := range syms {
			if syms[i].Name == symbolName {
				sym = &syms[i]
				break
			}
		}
		if sym == nil {
			// Symbol absent in this commit — past the symbol's introduction.
			return io.EOF
		}

		decl, body, sig := extractSymbolSnapshot(store, source, *sym)
		cref := makeRef(c)

		if prevWithSymbol == nil {
			// First (newest) commit with the symbol — establish baseline.
			newestDecl = decl
			newestBody = body
			newestSig = sig
			symbolKind = sym.Kind
		} else {
			if !lastModFound && decl != newestDecl {
				lastModified = prevWithSymbol
				lastModFound = true
			}
			if !bodyModFound && body != newestBody {
				bodyLastModified = prevWithSymbol
				bodyModFound = true
			}
			if !sigChangeFound && sig != newestSig {
				sigLastChanged = prevWithSymbol
				sigChangeFound = true
			}
		}
		introduced = cref
		prevWithSymbol = cref
		prevBlobSHA = blobSHA
		return nil
	})

	if walkErr != nil {
		return fmt.Sprintf("walking commits: %v", walkErr), true, nil
	}
	if introduced == nil {
		return fmt.Sprintf("symbol %q not found in %s at %s", symbolName, filePath, ref), true, nil
	}

	// If an aspect never changed during the walk, it was last set at introduction.
	if !lastModFound {
		lastModified = introduced
	}

	result := blameResult{
		Symbol:       symbolName,
		Path:         filePath,
		Introduced:   introduced,
		LastModified: lastModified,
	}
	if symbolKind == "function" {
		if !bodyModFound {
			bodyLastModified = introduced
		}
		if !sigChangeFound {
			sigLastChanged = introduced
		}
		result.BodyLastModified = bodyLastModified
		result.SignatureLastChanged = sigLastChanged
	}

	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// extractSymbolSnapshot returns the source text of (declaration, body,
// signature) for a symbol. Body and sig are empty strings when sym is not a
// function — those distinctions only make sense for callable symbols.
func extractSymbolSnapshot(store *gitindex.Store, source []byte, sym gitindex.SymbolInfo) (decl, body, sig string) {
	if sym.DeclStartByte >= 0 && sym.DeclEndByte <= len(source) {
		decl = string(source[sym.DeclStartByte:sym.DeclEndByte])
	}
	if sym.Kind != "function" {
		return decl, "", ""
	}
	children, err := store.QueryChildren(sym.NodeID)
	if err != nil {
		return decl, "", ""
	}
	for _, c := range children {
		switch {
		case c.NodeType == "parameter_list" || c.FieldName == "parameters":
			if c.StartByte >= 0 && c.EndByte <= len(source) {
				sig = string(source[c.StartByte:c.EndByte])
			}
		case c.FieldName == "body" || c.NodeType == "block" || c.NodeType == "compound_statement":
			if c.StartByte >= 0 && c.EndByte <= len(source) {
				body = string(source[c.StartByte:c.EndByte])
			}
		}
	}
	return decl, body, sig
}

// ---- git_index ----------------------------------------------------------------

func (h *Handler) handleGitIndex(args map[string]any) (string, bool, error) {
	ref := optString(args, "ref")
	if ref == "" {
		ref = "HEAD"
	}
	limitF, _ := args["limit"].(float64)
	limit := int(limitF)

	h.mu.Lock()
	m, err := h.requireModel()
	h.mu.Unlock()
	if err != nil {
		return err.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	if limit > 0 {
		n, err := m.GitIndex.IndexRange(ref, limit)
		if err != nil {
			return fmt.Sprintf("indexing commits: %v", err), true, nil
		}
		return fmt.Sprintf("Indexed %d commits from %s.", n, ref), false, nil
	}

	indexed := 0
	if err := m.GitIndex.IndexAll(ref, func(n int) { indexed = n }); err != nil {
		return fmt.Sprintf("indexing commits: %v", err), true, nil
	}
	return fmt.Sprintf("Indexed %d commits from %s.", indexed, ref), false, nil
}

// ---- semantic_diff ------------------------------------------------------------

func (h *Handler) handleSemanticDiff(args map[string]any) (string, bool, error) {
	base, err := requireString(args, "base")
	if err != nil {
		return err.Error(), true, nil
	}
	head := optString(args, "head")
	if head == "" {
		head = "HEAD"
	}
	pathFilter := optString(args, "path")

	h.mu.Lock()
	m, merr := h.requireModel()
	h.mu.Unlock()
	if merr != nil {
		return merr.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	baseSHA, err := repo.Resolve(base)
	if err != nil {
		return fmt.Sprintf("resolving base ref %q: %v", base, err), true, nil
	}
	headSHA, err := repo.Resolve(head)
	if err != nil {
		return fmt.Sprintf("resolving head ref %q: %v", head, err), true, nil
	}

	if err := m.GitIndex.EnsureCommitIndexed(baseSHA); err != nil {
		return fmt.Sprintf("indexing base commit: %v", err), true, nil
	}
	if err := m.GitIndex.EnsureCommitIndexed(headSHA); err != nil {
		return fmt.Sprintf("indexing head commit: %v", err), true, nil
	}

	result, err := semdiff.Diff(store, repo, baseSHA, headSHA)
	if err != nil {
		return fmt.Sprintf("computing semantic diff: %v", err), true, nil
	}

	// Apply path filter if specified.
	if pathFilter != "" {
		var filtered []semdiff.FileDiff
		for _, f := range result.Files {
			if f.Path == pathFilter || f.OldPath == pathFilter {
				filtered = append(filtered, f)
			}
		}
		result.Files = filtered
	}

	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// ---- api_changelog ------------------------------------------------------------

func (h *Handler) handleAPIChangelog(args map[string]any) (string, bool, error) {
	base, err := requireString(args, "base")
	if err != nil {
		return err.Error(), true, nil
	}
	head := optString(args, "head")
	if head == "" {
		head = "HEAD"
	}

	h.mu.Lock()
	m, merr := h.requireModel()
	h.mu.Unlock()
	if merr != nil {
		return merr.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	baseSHA, err := repo.Resolve(base)
	if err != nil {
		return fmt.Sprintf("resolving base ref %q: %v", base, err), true, nil
	}
	headSHA, err := repo.Resolve(head)
	if err != nil {
		return fmt.Sprintf("resolving head ref %q: %v", head, err), true, nil
	}

	if err := m.GitIndex.EnsureCommitIndexed(baseSHA); err != nil {
		return fmt.Sprintf("indexing base commit: %v", err), true, nil
	}
	if err := m.GitIndex.EnsureCommitIndexed(headSHA); err != nil {
		return fmt.Sprintf("indexing head commit: %v", err), true, nil
	}

	result, err := semdiff.Diff(store, repo, baseSHA, headSHA)
	if err != nil {
		return fmt.Sprintf("computing semantic diff: %v", err), true, nil
	}

	return semdiff.Changelog(result), false, nil
}

// ---- apply_equivalence -----------------------------------------------------

func (h *Handler) handleApplyEquivalence(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	direction, err := requireString(args, "direction")
	if err != nil {
		return err.Error(), true, nil
	}
	pathFilter := optString(args, "path")
	format := optBool(args, "format")

	var srcPatStr, dstPatStr string
	switch direction {
	case "left_to_right":
		// patterns set after we look up the equivalence
	case "right_to_left":
	default:
		return fmt.Sprintf("invalid direction %q (want left_to_right or right_to_left)", direction), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	equiv, err := m.LoadEquivalence(name)
	if err != nil {
		return fmt.Sprintf("loading equivalence: %v", err), true, nil
	}
	if equiv == nil {
		return fmt.Sprintf("no equivalence named %q", name), true, nil
	}

	if direction == "left_to_right" {
		srcPatStr, dstPatStr = equiv.LeftPattern, equiv.RightPattern
	} else {
		srcPatStr, dstPatStr = equiv.RightPattern, equiv.LeftPattern
	}

	// Expand the source-pattern set via the transitive closure: any other
	// pattern in dstPatStr's equivalence class is also a valid source for
	// this rewrite. The destination is fixed by the chosen direction.
	allEquivs, err := m.ListEquivalences()
	if err != nil {
		return fmt.Sprintf("listing equivalences: %v", err), true, nil
	}
	graph := buildEquivalenceGraph(allEquivs)
	sources := []string{srcPatStr}
	for _, p := range graph.nonPreferredPatternsIn(dstPatStr) {
		if p != srcPatStr {
			sources = append(sources, p)
		}
	}

	type compiled struct {
		src    *Pattern
		srcStr string
	}
	patterns := make([]compiled, 0, len(sources))
	for _, s := range sources {
		patterns = append(patterns, compiled{src: ParsePattern(s), srcStr: s})
	}

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	var changes []forest.FileChange
	var diffs []string
	totalMatches := 0

	for _, acc := range accessors {
		err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
			pf := &forest.ParsedFile{
				Path:           acc.Path(),
				OriginalSource: source,
				Tree:           tree,
				Adapter:        acc.Adapter(),
			}
			var fileMatches []equivalenceMatch
			for _, p := range patterns {
				fileMatches = append(fileMatches, findEquivalenceMatches(pf, p.src, dstPatStr)...)
			}
			if len(fileMatches) == 0 {
				return nil
			}
			// Sort by start byte; drop overlaps (keep the first encountered).
			sort.Slice(fileMatches, func(i, j int) bool {
				return fileMatches[i].StartByte < fileMatches[j].StartByte
			})
			deduped := fileMatches[:0]
			var lastEnd uint
			for _, m := range fileMatches {
				if m.StartByte < lastEnd {
					continue
				}
				deduped = append(deduped, m)
				lastEnd = m.EndByte
			}
			edits := equivalenceEdits(deduped)
			newSource := rewrite.ApplyEdits(source, edits)
			if string(newSource) == string(source) {
				return nil
			}
			if format {
				newSource, _ = rewrite.FormatSource(acc.Adapter(), newSource)
			}
			diff := rewrite.UnifiedDiff(acc.Path(), source, newSource)
			diffs = append(diffs, diff)
			changes = append(changes, forest.FileChange{
				Path:      acc.Path(),
				Original:  source,
				NewSource: newSource,
			})
			totalMatches += len(deduped)
			return nil
		})
		if err != nil {
			return fmt.Sprintf("applying equivalence in %s: %v", acc.Path(), err), true, nil
		}
	}

	if len(changes) == 0 {
		return fmt.Sprintf("Equivalence %q (%s) had no matches.", name, direction), false, nil
	}

	h.phase.pending = &PendingChanges{Changes: changes, Diffs: diffs}

	var sb strings.Builder
	derivedNote := ""
	if len(sources) > 1 {
		derivedNote = fmt.Sprintf(" (including %d derived source pattern(s))", len(sources)-1)
	}
	fmt.Fprintf(&sb, "Applied equivalence %q (%s)%s: %d match(es) in %d file(s). Call apply to write.\n\n",
		name, direction, derivedNote, totalMatches, len(changes))
	h.writeDiffs(&sb, args, diffs)
	return sb.String(), false, nil
}

// ---- check_equivalences ----------------------------------------------------

func (h *Handler) handleCheckEquivalences(args map[string]any) (string, bool, error) {
	pathFilter := optString(args, "path")

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	equivs, err := m.ListEquivalences()
	if err != nil {
		return fmt.Sprintf("listing equivalences: %v", err), true, nil
	}
	graph := buildEquivalenceGraph(equivs)

	// Build the actionable scan list: for each class with a unanimous
	// preferred pattern, every other pattern in the class is "non-preferred"
	// and counts as a violation. This naturally honours derived equivalences
	// — patterns that share a class only via a transitive chain still appear.
	type scanPattern struct {
		nonPreferred string
		preferred    string
		classIdx     int
	}
	var scans []scanPattern
	classesWithPref := 0
	for idx, pref := range graph.preferred {
		if pref == "" {
			continue
		}
		classesWithPref++
		for _, p := range graph.classes[idx] {
			if p == pref {
				continue
			}
			scans = append(scans, scanPattern{nonPreferred: p, preferred: pref, classIdx: idx})
		}
	}
	if classesWithPref == 0 {
		return "No equivalences with a preferred direction defined.", false, nil
	}

	accessors, err := m.FileAccessors(pathFilter)
	if err != nil {
		return fmt.Sprintf("listing files: %v", err), true, nil
	}

	type violation struct {
		source string // e.g. "equivalence:left↔right" or "equivalence:taught-name"
		path   string
		match  equivalenceMatch
	}
	var violations []violation

	for _, sp := range scans {
		srcPat := ParsePattern(sp.nonPreferred)
		// Try to find a taught equivalence connecting these two patterns to
		// give the violation a meaningful source label; fall back to "derived".
		label := equivalenceLabel(equivs, sp.nonPreferred, sp.preferred)

		for _, acc := range accessors {
			err := acc.WithTree(func(source []byte, tree *tree_sitter.Tree) error {
				pf := &forest.ParsedFile{
					Path:           acc.Path(),
					OriginalSource: source,
					Tree:           tree,
					Adapter:        acc.Adapter(),
				}
				matches := findEquivalenceMatches(pf, srcPat, sp.preferred)
				for _, m := range matches {
					violations = append(violations, violation{
						source: label,
						path:   acc.Path(),
						match:  m,
					})
				}
				return nil
			})
			if err != nil {
				return fmt.Sprintf("checking equivalences in %s: %v", acc.Path(), err), true, nil
			}
		}
	}

	if len(violations) == 0 {
		return fmt.Sprintf("All %d equivalence class(es) with preferred direction are satisfied.", classesWithPref), false, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d violation(s) across %d equivalence class(es):\n\n", len(violations), classesWithPref)
	for _, v := range violations {
		fmt.Fprintf(&sb, "  %s:%d:%d [%s]\n    %s\n    → %s\n\n",
			v.path, v.match.Line, v.match.Column, v.source, v.match.Original, v.match.Rewrite)
	}
	return sb.String(), false, nil
}

// equivalenceLabel returns the name of a taught equivalence directly
// connecting `from` and `to` (in either order), or "derived" if no such
// pair was directly taught.
func equivalenceLabel(equivs []store.Equivalence, from, to string) string {
	for _, e := range equivs {
		if (e.LeftPattern == from && e.RightPattern == to) || (e.LeftPattern == to && e.RightPattern == from) {
			return e.Name
		}
	}
	return "derived"
}

// ---- teach_equivalence / list_equivalences / delete_equivalence -------------

func (h *Handler) handleTeachEquivalence(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}
	leftPattern, err := requireString(args, "left_pattern")
	if err != nil {
		return err.Error(), true, nil
	}
	rightPattern, err := requireString(args, "right_pattern")
	if err != nil {
		return err.Error(), true, nil
	}
	description := optString(args, "description")
	direction := optString(args, "preferred_direction")

	if leftPattern == rightPattern {
		return "left_pattern and right_pattern must differ", true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	if err := m.SaveEquivalence(name, description, leftPattern, rightPattern, direction); err != nil {
		return fmt.Sprintf("saving equivalence: %v", err), true, nil
	}

	return fmt.Sprintf("Equivalence %q saved.", name), false, nil
}

func (h *Handler) handleListEquivalences(_ map[string]any) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	equivs, err := m.ListEquivalences()
	if err != nil {
		return fmt.Sprintf("listing equivalences: %v", err), true, nil
	}

	if len(equivs) == 0 {
		return "No equivalences saved.", false, nil
	}

	graph := buildEquivalenceGraph(equivs)

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d equivalence(s) [taught]:\n", len(equivs))
	for _, e := range equivs {
		fmt.Fprintf(&sb, "  %s: %s ↔ %s", e.Name, e.LeftPattern, e.RightPattern)
		if e.PreferredDirection != "" {
			fmt.Fprintf(&sb, " [prefers %s]", e.PreferredDirection)
		}
		if e.Description != "" {
			fmt.Fprintf(&sb, " — %s", e.Description)
		}
		sb.WriteString("\n")
	}

	// Derived pairs: every (a, b) within a class that wasn't taught directly.
	type derivedPair struct {
		left, right, preferred string
		classIdx               int
	}
	var derived []derivedPair
	for idx, members := range graph.classes {
		if len(members) < 3 {
			continue // a class of 1 has no pairs; a class of 2 has only the taught pair
		}
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				pair := unorderedPair(members[i], members[j])
				if graph.taught[pair] {
					continue
				}
				derived = append(derived, derivedPair{
					left:      members[i],
					right:     members[j],
					preferred: graph.preferred[idx],
					classIdx:  idx,
				})
			}
		}
	}
	if len(derived) > 0 {
		fmt.Fprintf(&sb, "\n%d equivalence(s) [derived via transitive closure]:\n", len(derived))
		for _, d := range derived {
			fmt.Fprintf(&sb, "  %s ↔ %s", d.left, d.right)
			if d.preferred != "" {
				if d.preferred == d.left {
					sb.WriteString(" [prefers left]")
				} else if d.preferred == d.right {
					sb.WriteString(" [prefers right]")
				}
			}
			sb.WriteString("\n")
		}
	}

	return sb.String(), false, nil
}

func (h *Handler) handleDeleteEquivalence(args map[string]any) (string, bool, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	m, err := h.requireModel()
	if err != nil {
		return err.Error(), true, nil
	}

	deleted, err := m.DeleteEquivalence(name)
	if err != nil {
		return fmt.Sprintf("deleting equivalence: %v", err), true, nil
	}
	if !deleted {
		return fmt.Sprintf("No equivalence named %q.", name), false, nil
	}
	return fmt.Sprintf("Equivalence %q deleted.", name), false, nil
}

// ---- git_semantic_bisect ------------------------------------------------------

func (h *Handler) handleGitSemanticBisect(args map[string]any) (string, bool, error) {
	predicateStr, err := requireString(args, "predicate")
	if err != nil {
		return err.Error(), true, nil
	}
	good, err := requireString(args, "good")
	if err != nil {
		return err.Error(), true, nil
	}
	bad, err := requireString(args, "bad")
	if err != nil {
		return err.Error(), true, nil
	}

	pred, err := bisect.ParsePredicate(predicateStr)
	if err != nil {
		return err.Error(), true, nil
	}

	h.mu.Lock()
	m, merr := h.requireModel()
	h.mu.Unlock()
	if merr != nil {
		return merr.Error(), true, nil
	}

	if m.GitIndex == nil {
		return "git index is not available (project root is not inside a git repository)", true, nil
	}

	repo := m.GitIndex.Repo()
	store := m.GitIndex.Store()

	goodSHA, err := repo.Resolve(good)
	if err != nil {
		return fmt.Sprintf("resolving good ref %q: %v", good, err), true, nil
	}
	badSHA, err := repo.Resolve(bad)
	if err != nil {
		return fmt.Sprintf("resolving bad ref %q: %v", bad, err), true, nil
	}

	result, err := bisect.Bisect(m.GitIndex, store, repo, pred, goodSHA, badSHA)
	if err != nil {
		return fmt.Sprintf("bisecting: %v", err), true, nil
	}

	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// ---- merge_three_way ---------------------------------------------------------

// mergeThreeWayResponse is the JSON shape returned by merge_three_way.
type mergeThreeWayResponse struct {
	Merged    string           `json:"merged"`
	Conflicts []merge.Conflict `json:"conflicts"`
	Stats     merge.Stats      `json:"stats"`
	Clean     bool             `json:"clean"`
}

// handleMergeThreeWay performs an AST-aware three-way merge between three
// blobs. Each side may be supplied as inline content or as a file path.
//
// The tool is stateless — it does not require a parsed model and works
// without an active project root. Callers (rebase bots, multi-root PR
// flows) can invoke it before binding a session via parse().
func (h *Handler) handleMergeThreeWay(args map[string]any) (string, bool, error) {
	base, err := loadMergeSide(args, "base")
	if err != nil {
		return err.Error(), true, nil
	}
	ours, err := loadMergeSide(args, "ours")
	if err != nil {
		return err.Error(), true, nil
	}
	theirs, err := loadMergeSide(args, "theirs")
	if err != nil {
		return err.Error(), true, nil
	}

	pathHint := optString(args, "path")
	if pathHint == "" {
		pathHint = optString(args, "ours_path")
	}

	language := optString(args, "language")
	adapter, err := pickMergeAdapter(language, pathHint)
	if err != nil {
		return err.Error(), true, nil
	}

	style := optString(args, "marker_style")
	res, err := merge.Merge(base, ours, theirs, adapter, merge.Options{Path: pathHint, Style: style})
	if err != nil {
		return fmt.Sprintf("merge: %v", err), true, nil
	}

	resp := mergeThreeWayResponse{
		Merged:    string(res.Merged),
		Conflicts: res.Conflicts,
		Stats:     res.Stats,
		Clean:     len(res.Conflicts) == 0,
	}
	out, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return fmt.Sprintf("marshalling result: %v", err), true, nil
	}
	return string(out), false, nil
}

// loadMergeSide returns the bytes for one side of a merge given args
// containing either "<side>_content" (inline) or "<side>_path" (file).
// At least one must be provided.
func loadMergeSide(args map[string]any, side string) ([]byte, error) {
	if v, ok := args[side+"_content"].(string); ok {
		return []byte(v), nil
	}
	if p, ok := args[side+"_path"].(string); ok && p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("reading %s_path %q: %v", side, p, err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("either %s_content or %s_path is required", side, side)
}

// pickMergeAdapter resolves a language adapter from an explicit language
// hint (preferred) or from a file path's extension.
func pickMergeAdapter(language, path string) (adapters.LanguageAdapter, error) {
	if language != "" {
		a := adapters.ForExtension(language)
		if a == nil {
			return nil, fmt.Errorf("unknown language %q", language)
		}
		return a, nil
	}
	if path == "" {
		return nil, fmt.Errorf("specify language or supply path/ours_path with a recognised extension")
	}
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		return nil, fmt.Errorf("no extension on path %q; supply language", path)
	}
	a := adapters.ForExtension(ext)
	if a == nil {
		return nil, fmt.Errorf("no adapter for extension %q", ext)
	}
	return a, nil
}
