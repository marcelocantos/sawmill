// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package mcp implements the Sawmill MCP tool handler. Each MCP session gets
// its own *Handler instance via the SessionPool, which holds the per-session
// CodebaseModel, pending changes, and backups.
package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/model"
)

// FileRename records a pending file rename (from -> to, both absolute).
type FileRename struct {
	From string
	To   string
}

// PendingChanges holds the last set of pending file changes produced by a
// transform/rename/codegen call, waiting for an explicit apply.
type PendingChanges struct {
	Changes []forest.FileChange
	Diffs   []string
	Renames []FileRename // file renames to perform on apply
}

// LastBackups holds the undo manifest written by the most recent apply, so
// that undo can restore the pre-apply state.
type LastBackups struct {
	Manifest *forest.ApplyManifest
}

// ModelLoader resolves a project root to a CodebaseModel and a release
// callback. Implementations can ref-count shared models (see modelpool.Pool)
// or return one-shot models that the release callback closes directly.
//
// Returning (nil, nil, err) signals a load failure.
type ModelLoader func(root string) (*model.CodebaseModel, func(), error)

// directLoader loads a fresh model and closes it on release. Used when no
// shared pool is configured (notably for in-memory tests).
func directLoader(root string) (*model.CodebaseModel, func(), error) {
	m, err := model.Load(root)
	if err != nil {
		return nil, nil, err
	}
	return m, func() { _ = m.Close() }, nil
}

// Handler holds the per-session state for a single MCP client.
//
// All exported methods are safe for concurrent use — the mu field serialises
// access to phase.
type Handler struct {
	// callMu makes each tool call one step: binding the root and running
	// the tool happen under it, so a concurrent call on the same session
	// cannot switch the project in between.
	callMu sync.Mutex
	mu     sync.Mutex
	// phase is nil while unbound: before the first parse, and after Close.
	phase *boundPhase

	loader ModelLoader
}

// boundPhase is the session's state while a model is bound. The preview and
// the undo manifest live inside it, so dropping the model drops them too.
//
// The live shapes are:
//   - bound: pending and lastBackups nil (after parse);
//   - preview: pending set (after a transform);
//   - applied: lastBackups set (after apply);
//   - preview over undo: both set (a transform after apply, or an apply
//     whose content was written before a rename failed).
type boundPhase struct {
	model       *model.CodebaseModel
	release     func()          // may be nil
	pending     *PendingChanges // preview waiting for apply
	lastBackups *LastBackups    // manifest of the last apply, for undo
}

// NewHandler creates a new Handler with the default direct loader. The model
// is nil until the first successful parse call.
func NewHandler() *Handler {
	return &Handler{loader: directLoader}
}

// NewHandlerWithLoader creates a new Handler whose parse calls use the given
// loader. Use this when sharing models across sessions via a pool.
func NewHandlerWithLoader(loader ModelLoader) *Handler {
	if loader == nil {
		loader = directLoader
	}
	return &Handler{loader: loader}
}

// NewHandlerWithModel creates a Handler pre-loaded with an existing
// CodebaseModel. The release callback (if non-nil) is invoked on Close.
// Subsequent parse calls fall back to a direct loader.
func NewHandlerWithModel(m *model.CodebaseModel, release func()) *Handler {
	h := &Handler{loader: directLoader}
	if m != nil {
		h.phase = &boundPhase{model: m, release: release}
	}
	return h
}

// Close releases the model and drops the phase, with any preview and undo
// manifest. Safe to call multiple times.
func (h *Handler) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.phase != nil && h.phase.release != nil {
		h.phase.release()
	}
	h.phase = nil
}

// Call dispatches an MCP tool call by name.
// Returns (text, isError, err) where isError means a tool-level error
// (returned to the user) vs err which is a transport/system error.
func (h *Handler) Call(name string, args map[string]any) (string, bool, error) {
	text, warnings, isError, err := h.callWithWarnings(name, args)
	return text + formatRefreshWarnings(warnings), isError, err
}

func formatRefreshWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	return "\nWARNING: Some project paths could not be indexed:\n  " + strings.Join(warnings, "\n  ") + "\n"
}

func (h *Handler) callWithWarnings(name string, args map[string]any) (string, []string, bool, error) {
	h.callMu.Lock()
	defer h.callMu.Unlock()
	var warnings []string
	if name != "parse" {
		var err error
		warnings, err = h.autoBind(args)
		if err != nil {
			return err.Error(), nil, true, nil
		}
	}
	text, isError, err := h.dispatch(name, args)
	return text, warnings, isError, err
}

func (h *Handler) dispatch(name string, args map[string]any) (string, bool, error) {
	switch name {
	case "parse":
		return h.handleParse(args)
	case "rename":
		return h.handleRename(args)
	case "rename_file":
		return h.handleRenameFile(args)
	case "query":
		return h.handleQuery(args)
	case "find_symbol":
		return h.handleFindSymbol(args)
	case "search_code":
		return h.handleSearchCode(args)
	case "semantic_search":
		return h.handleSemanticSearch(args)
	case "graph_expand":
		return h.handleGraphExpand(args)
	case "central_symbols":
		return h.handleCentralSymbols(args)
	case "index_status":
		return h.handleIndexStatus(args)
	case "find_references":
		return h.handleFindReferences(args)
	case "transform":
		return h.handleTransform(args)
	case "transform_batch":
		return h.handleTransformBatch(args)
	case "codegen":
		return h.handleCodegen(args)
	case "apply":
		return h.handleApply(args)
	case "undo":
		return h.handleUndo(args)
	case "teach_recipe":
		return h.handleTeachRecipe(args)
	case "instantiate":
		return h.handleInstantiate(args)
	case "list_recipes":
		return h.handleListRecipes(args)
	case "teach_convention":
		return h.handleTeachConvention(args)
	case "check_conventions":
		return h.handleCheckConventions(args)
	case "list_conventions":
		return h.handleListConventions(args)
	case "get_agent_prompt":
		return h.handleGetAgentPrompt(args)
	case "languages":
		return h.handleLanguages(args)
	case "teach_by_example":
		return h.handleTeachByExample(args)
	case "add_parameter":
		return h.handleAddParameter(args)
	case "remove_parameter":
		return h.handleRemoveParameter(args)
	case "clone_and_adapt":
		return h.handleCloneAndAdapt(args)
	case "hover":
		return h.handleHover(args)
	case "definition":
		return h.handleDefinition(args)
	case "lsp_references":
		return h.handleLspReferences(args)
	case "diagnostics":
		return h.handleDiagnostics(args)
	case "add_field":
		return h.handleAddField(args)
	case "dependency_usage":
		return h.handleDependencyUsage(args)
	case "teach_invariant":
		return h.handleTeachInvariant(args)
	case "check_invariants":
		return h.handleCheckInvariants(args)
	case "list_invariants":
		return h.handleListInvariants(args)
	case "delete_invariant":
		return h.handleDeleteInvariant(args)
	case "migrate_type":
		return h.handleMigrateType(args)
	case "git_index":
		return h.handleGitIndex(args)
	case "git_log":
		return h.handleGitLog(args)
	case "git_diff_summary":
		return h.handleGitDiffSummary(args)
	case "git_blame_symbol":
		return h.handleGitBlameSymbol(args)
	case "semantic_diff":
		return h.handleSemanticDiff(args)
	case "api_changelog":
		return h.handleAPIChangelog(args)
	case "git_semantic_bisect":
		return h.handleGitSemanticBisect(args)
	case "teach_equivalence":
		return h.handleTeachEquivalence(args)
	case "list_equivalences":
		return h.handleListEquivalences(args)
	case "delete_equivalence":
		return h.handleDeleteEquivalence(args)
	case "apply_equivalence":
		return h.handleApplyEquivalence(args)
	case "check_equivalences":
		return h.handleCheckEquivalences(args)
	case "teach_fix":
		return h.handleTeachFix(args)
	case "list_fixes":
		return h.handleListFixes(args)
	case "delete_fix":
		return h.handleDeleteFix(args)
	case "auto_fix":
		return h.handleAutoFix(args)
	case "seed_fixes":
		return h.handleSeedFixes(args)
	case "learn_from_observation":
		return h.handleLearnFromObservation(args)
	case "promote_constant":
		return h.handlePromoteConstant(args)
	case "extract_to_env":
		return h.handleExtractToEnv(args)
	case "migrate_pattern":
		return h.handleMigratePattern(args)
	case "transform_multi_root":
		return h.handleTransformMultiRoot(args)
	case "apply_multi_root_pr":
		return h.handleApplyMultiRootPR(args)
	case "merge_three_way":
		return h.handleMergeThreeWay(args)
	case "behavioural_equiv":
		return h.handleBehaviouralEquiv(args)
	case "teach_concept":
		return h.handleTeachConcept(args)
	case "list_concepts":
		return h.handleListConcepts(args)
	case "delete_concept":
		return h.handleDeleteConcept(args)
	case "find_by_concept":
		return h.handleFindByConcept(args)
	default:
		return "", false, fmt.Errorf("unknown tool: %s", name)
	}
}

// HandlerResolver returns the Handler bound to the calling MCP session,
// creating one on first use. A nil ctx returns a transient handler.
type HandlerResolver func(ctx context.Context) *Handler

// RegisterTools registers Sawmill's tools with the given mcp-go server: the
// core set by default, every tool when AllToolsEnabled.
// Each tool's handler resolves the per-session *Handler via resolve() and
// dispatches by tool name through Handler.Call.
func RegisterTools(srv *server.MCPServer, resolve HandlerResolver) {
	defs := CoreDefinitions()
	if AllToolsEnabled() {
		defs = Definitions()
	}
	for _, def := range defs {
		name := def.Name
		srv.AddTool(def, makeToolHandler(srv, resolve, name))
	}
}

func makeToolHandler(srv *server.MCPServer, resolve HandlerResolver, name string) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		h := resolve(ctx)
		if h == nil {
			return mcpgo.NewToolResultError("no handler available for session"), nil
		}
		args := req.GetArguments()
		if args == nil {
			args = map[string]any{}
		}
		// An unbound session with nothing in the call to bind from asks the
		// client for its workspace roots, so a first call needs no parse.
		if srv != nil && name != "parse" && h.unbound() && bindTarget(args) == "" {
			if root := clientRoot(ctx, srv); root != "" {
				// A hint, not a request: it binds only a session that is
				// still unbound when the call runs.
				args[clientRootArg] = root
			}
		}
		text, warnings, isError, err := h.callWithWarnings(name, args)
		if err != nil {
			return mcpgo.NewToolResultErrorFromErr("internal error", err), nil
		}
		result := mcpgo.NewToolResultText(text)
		result.IsError = isError
		if len(warnings) != 0 {
			result.Content = append(result.Content, mcpgo.NewTextContent(formatRefreshWarnings(warnings)))
		}
		return result, nil
	}
}

// Definitions returns the MCP tool definitions for all Sawmill tools.
// They are registered automatically by RegisterTools; exposed here for
// introspection and testing.
func Definitions() []mcpgo.Tool {
	return decorate(rawDefinitions())
}

func rawDefinitions() []mcpgo.Tool {
	return []mcpgo.Tool{
		// parse
		mcpgo.NewTool("parse",
			mcpgo.WithDescription("Parse a source tree. The first call in an MCP session must specify path; subsequent calls re-use the loaded model. Returns a summary of the parsed codebase."),
			mcpgo.WithString("path",
				mcpgo.Description("Root directory or single file to parse (required on first call in a session)"),
			),
		),

		// rename
		mcpgo.NewTool("rename",
			mcpgo.WithDescription("Scope-aware AST rename of an identifier. For Go and Python, renames only the targeted binding (not every text match): without an anchor, module/file-scope bindings of `from` plus free references; nested/shadowing same-named locals are left alone. Pass offset or line+column to select a specific binding (e.g. a parameter or shadowed local). Other languages fall back to identifier-query text matching. Produces a diff preview; call apply to write changes."),
			mcpgo.WithString("from",
				mcpgo.Required(),
				mcpgo.Description("Identifier to rename"),
			),
			mcpgo.WithString("to",
				mcpgo.Required(),
				mcpgo.Description("New identifier name"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after renaming"),
			),
			mcpgo.WithNumber("offset",
				mcpgo.Description("Byte offset of an identifier occurrence that anchors which binding to rename (Go/Python). Prefer this or line+column when renaming a local/parameter."),
			),
			mcpgo.WithNumber("line",
				mcpgo.Description("1-based line of an identifier occurrence that anchors the binding (Go/Python). Used with column; ignored if offset is set."),
			),
			mcpgo.WithNumber("column",
				mcpgo.Description("1-based column (default 1) for the line anchor."),
			),
		),

		// rename_file
		mcpgo.NewTool("rename_file",
			mcpgo.WithDescription("Rename a file and update all import/include/require paths that reference it across the codebase. Produces a diff preview; call apply to write changes."),
			mcpgo.WithString("from",
				mcpgo.Required(),
				mcpgo.Description("Current file path (relative to project root)"),
			),
			mcpgo.WithString("to",
				mcpgo.Required(),
				mcpgo.Description("New file path (relative to project root)"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on files with updated imports"),
			),
		),

		// query
		mcpgo.NewTool("query",
			mcpgo.WithDescription("Find AST nodes matching a kind/name pattern or a raw Tree-sitter query. Returns matches without modifying files. Set format=\"json\" for a structured array of {file, line, column, kind, name, snippet} objects suitable for programmatic consumption."),
			mcpgo.WithString("kind",
				mcpgo.Description("Abstract kind: function, call, class/struct/type, import"),
			),
			mcpgo.WithString("name",
				mcpgo.Description("Name filter (supports * glob)"),
			),
			mcpgo.WithString("file",
				mcpgo.Description("Restrict to files whose path contains this substring"),
			),
			mcpgo.WithString("raw_query",
				mcpgo.Description("Raw Tree-sitter S-expression query (alternative to kind/name/file)"),
			),
			mcpgo.WithString("capture",
				mcpgo.Description("Which capture to use from the raw query"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default, human-readable) or \"json\" (array of QueryMatch objects)"),
			),
		),

		// find_symbol
		mcpgo.NewTool("find_symbol",
			mcpgo.WithDescription("Look up a symbol by name in the persistent symbol index."),
			mcpgo.WithString("symbol",
				mcpgo.Required(),
				mcpgo.Description("Symbol name to find"),
			),
			mcpgo.WithString("kind",
				mcpgo.Description("Optional kind filter (function, type, call, …)"),
			),
		),

		// index_status
		mcpgo.NewTool("index_status",
			mcpgo.WithDescription("Report the current state of Sawmill's discovery indexes — symbol / FTS / vector counts, PageRank coverage, and (if the summariser is enabled) per-prompt summary coverage with running cost and failure totals. Useful when you suspect a tier is missing data (e.g. semantic_search returns no vec hits because the embedder isn't running)."),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// central_symbols
		mcpgo.NewTool("central_symbols",
			mcpgo.WithDescription("Return the load-bearing symbols of the codebase, ranked by a weighted PageRank over the symbol reference graph (call edges weighted highest, then type uses, then imports). Useful for orienting yourself in an unfamiliar repo or scoping a refactor to the symbols most depended on. Filterable by kind and path glob."),
			mcpgo.WithString("path_glob",
				mcpgo.Description("Optional SQL GLOB pattern restricting results by file path (e.g. 'go/mcp/*')"),
			),
			mcpgo.WithString("kind",
				mcpgo.Description("Optional symbol-kind filter (function, type, method, ...)"),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Maximum number of symbols to return (default 20)"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// graph_expand
		mcpgo.NewTool("graph_expand",
			mcpgo.WithDescription("Walk the symbol reference graph. direction=\"forward\" returns edges leaving the named symbol (who does X call / what types does X use / what does X import). direction=\"reverse\" returns edges that point AT the symbol (who calls X / who uses type X). Edges have provenance: every hit lists src, dst, edge kind, and the source location, so the agent can chase the result back to code. source picks which graph: syntactic (Tree-sitter captures, the default), semantic (LLM-extracted kg_edges with confidence scores), or both."),
			mcpgo.WithString("symbol",
				mcpgo.Required(),
				mcpgo.Description("Symbol name to expand around"),
			),
			mcpgo.WithString("direction",
				mcpgo.Description("\"forward\" (out-edges, default) or \"reverse\" (in-edges)"),
			),
			mcpgo.WithString("edge_kind",
				mcpgo.Description("Optional edge-kind filter. Syntactic: call, type_use, import_use. Semantic: calls, reads, writes, throws, returns."),
			),
			mcpgo.WithString("symbol_kind",
				mcpgo.Description("Optional symbol-kind filter applied to the symbol parameter (function, type, method, …)"),
			),
			mcpgo.WithString("source",
				mcpgo.Description("Which graph to walk: \"syntactic\" (default — Tree-sitter), \"semantic\" (LLM kg_edges), or \"both\" (union with provenance)."),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// search_code
		mcpgo.NewTool("search_code",
			mcpgo.WithDescription("Full-text search over the symbol discovery index — name, signature, and leading doc/comments. Bare terms are auto-expanded as prefix matches and camelCase/snake_case subwords are individually searchable (so 'parse' matches both 'Parser' and 'parseConnection'). For advanced control pass FTS5 syntax directly (quoted phrases, AND/OR/NOT, prefix*). Returns ranked hits with file:line ranges, kind, and matching signature/doc snippets."),
			mcpgo.WithString("query",
				mcpgo.Required(),
				mcpgo.Description("Search expression. Plain words are auto-expanded to prefix matches; use FTS5 syntax for precise queries."),
			),
			mcpgo.WithString("kind",
				mcpgo.Description("Optional kind filter (function, type, method, field, import, call)"),
			),
			mcpgo.WithString("path_glob",
				mcpgo.Description("Optional SQL GLOB pattern restricting results by file path (e.g. 'go/mcp/*')"),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Maximum number of hits to return (default 50)"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// semantic_search
		mcpgo.NewTool("semantic_search",
			mcpgo.WithDescription("Natural-language search over the codebase. Fuses three signals via reciprocal-rank-fusion: BM25 (from search_code), cosine over a local vector embedding of each symbol, and a one-hop graph expansion that surfaces callers of the BM25 hits. Each result lists a `why` field showing which signals contributed (bm25, vec, graph) so surprising hits can be debugged. The vector tier is active only when SAWMILL_EMBED_MODEL is set in the environment and the configured embedding server is reachable — without it semantic_search degrades cleanly to BM25 + graph."),
			mcpgo.WithString("query",
				mcpgo.Required(),
				mcpgo.Description("Natural-language search query, e.g. \"where do we parse connection strings\""),
			),
			mcpgo.WithString("kind",
				mcpgo.Description("Optional symbol-kind filter"),
			),
			mcpgo.WithString("path_glob",
				mcpgo.Description("Optional SQL GLOB pattern restricting results by file path"),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Maximum number of hits to return (default 20)"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// find_references
		mcpgo.NewTool("find_references",
			mcpgo.WithDescription("Find all call sites for a symbol. By default this restricts results to owned (project-local) source — vendored/external library files are indexed in API-only mode and never carry call symbols. Pass include_libraries=true to widen the search to any library files that happen to have call symbols (legacy stores from before the scope split, mostly)."),
			mcpgo.WithString("symbol",
				mcpgo.Required(),
				mcpgo.Description("Symbol name to search for call sites"),
			),
			mcpgo.WithBoolean("include_libraries",
				mcpgo.Description("If true, also return call sites from library-scope files. Default false."),
			),
		),

		// transform
		mcpgo.NewTool("transform",
			mcpgo.WithDescription("Apply a structural transformation to AST nodes. Supports declarative match/act, teach-by-example templates, and JavaScript transforms."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("kind",
				mcpgo.Description("Abstract kind: function, call, class/struct/type, import"),
			),
			mcpgo.WithString("name",
				mcpgo.Description("Name filter (supports * glob)"),
			),
			mcpgo.WithString("file",
				mcpgo.Description("Restrict to files whose path contains this substring"),
			),
			mcpgo.WithString("raw_query",
				mcpgo.Description("Raw Tree-sitter S-expression query"),
			),
			mcpgo.WithString("capture",
				mcpgo.Description("Which capture to use from the raw query"),
			),
			mcpgo.WithString("action",
				mcpgo.Description("Declarative action: replace, wrap, unwrap, prepend_statement, append_statement, remove, replace_name, replace_body"),
			),
			mcpgo.WithString("code",
				mcpgo.Description("Replacement code for replace/prepend/append/replace_name/replace_body actions"),
			),
			mcpgo.WithString("before",
				mcpgo.Description("Code to insert before the matched node for the wrap action"),
			),
			mcpgo.WithString("after",
				mcpgo.Description("Code to insert after the matched node for the wrap action"),
			),
			mcpgo.WithString("transform_fn",
				mcpgo.Description("JavaScript function (node) => result for JS-based transforms"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after transforming"),
			),
		),

		// transform_batch
		mcpgo.NewTool("transform_batch",
			mcpgo.WithDescription("Apply an ordered list of transforms to a codebase. Each element of transforms is a JSON object with the same fields as the transform tool."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after all transforms"),
			),
			mcpgo.WithString("transforms",
				mcpgo.Required(),
				mcpgo.Description("JSON array of transform specifications"),
			),
		),

		// transform_multi_root
		mcpgo.NewTool("transform_multi_root",
			mcpgo.WithDescription("Apply an ordered list of transforms across multiple project roots in a single call. Each root is loaded or reused from the shared model pool. Returns per-root diff bundles keyed by absolute root path. Does not modify the session's pending state — use apply/undo on individual parse sessions to write changes."),
			mcpgo.WithString("roots",
				mcpgo.Required(),
				mcpgo.Description("JSON array of absolute project root paths"),
			),
			mcpgo.WithString("transforms",
				mcpgo.Required(),
				mcpgo.Description("JSON array of transform specifications (same shape as transform_batch)"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after all transforms"),
			),
		),

		// codegen
		mcpgo.NewTool("codegen",
			mcpgo.WithDescription("Run a JavaScript codegen program against the entire codebase. The program receives a ctx object with methods for querying symbols, navigating structure, and making edits."),
			mcpgo.WithString("path",
				mcpgo.Description("Root directory to operate on (defaults to parsed root)"),
			),
			mcpgo.WithString("program",
				mcpgo.Required(),
				mcpgo.Description("JavaScript codegen program"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on changed files"),
			),
			mcpgo.WithBoolean("validate",
				mcpgo.Description("Validate changes for parse errors and structural issues"),
			),
		),

		// apply
		mcpgo.NewTool("apply",
			mcpgo.WithDescription("Apply pending changes to disk. Call after any transform/rename/codegen that produced diffs you want to keep."),
			mcpgo.WithBoolean("confirm",
				mcpgo.Required(),
				mcpgo.Description("Must be true to actually write files"),
			),
		),

		// undo
		mcpgo.NewTool("undo",
			mcpgo.WithDescription("Restore files from the backups created by the last apply."),
		),

		// teach_recipe
		mcpgo.NewTool("teach_recipe",
			mcpgo.WithDescription("Save a named, parameterised transformation recipe for later use with instantiate."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Recipe name"),
			),
			mcpgo.WithString("description",
				mcpgo.Description("Human-readable description of what the recipe does"),
			),
			mcpgo.WithString("params",
				mcpgo.Description("JSON array of parameter names"),
			),
			mcpgo.WithString("steps",
				mcpgo.Required(),
				mcpgo.Description("JSON array of transform step specifications"),
			),
		),

		// instantiate
		mcpgo.NewTool("instantiate",
			mcpgo.WithDescription("Run a saved recipe with concrete parameter values."),
			mcpgo.WithString("recipe",
				mcpgo.Required(),
				mcpgo.Description("Recipe name"),
			),
			mcpgo.WithString("params",
				mcpgo.Description("JSON object mapping parameter names to values"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after instantiating"),
			),
		),

		// list_recipes
		mcpgo.NewTool("list_recipes",
			mcpgo.WithDescription("List all saved recipes."),
		),

		// teach_convention
		mcpgo.NewTool("teach_convention",
			mcpgo.WithDescription("Save a named convention check (JavaScript program) that can be run with check_conventions."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Convention name"),
			),
			mcpgo.WithString("description",
				mcpgo.Description("What the convention enforces"),
			),
			mcpgo.WithString("check_program",
				mcpgo.Required(),
				mcpgo.Description("JavaScript program that returns an array of violation strings"),
			),
		),

		// check_conventions
		mcpgo.NewTool("check_conventions",
			mcpgo.WithDescription("Run all saved convention checks against the codebase and report violations. Convention check programs may return either an array of strings (legacy) or an array of {file, line, column, severity, rule, message, snippet, suggested_fix} objects. Set format=\"json\" to receive a structured array of Violation objects suitable for programmatic consumption."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default, human-readable) or \"json\" (Violation array)"),
			),
		),

		// list_conventions
		mcpgo.NewTool("list_conventions",
			mcpgo.WithDescription("List all saved convention checks."),
		),

		// get_agent_prompt
		mcpgo.NewTool("get_agent_prompt",
			mcpgo.WithDescription("Return the Sawmill agent guide — a detailed reference for AI coding agents on how to use all Sawmill tools."),
		),

		// languages
		mcpgo.NewTool("languages",
			mcpgo.WithDescription("Report Sawmill language support and capability caveats. Call with no language to list every supported language and a one-line summary; pass language (id, name, or extension, e.g. \"lua\", \"bash\", \".proto\") for the full capability card including notes agents must read before rename/add_field. Prefer this over assuming every language has full Go/Python-tier support."),
			mcpgo.WithString("language",
				mcpgo.Description("Optional language id, name, or file extension (e.g. \"go\", \"SQL\", \"sh\", \".proto\"). Omit to list all."),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default) or \"json\""),
			),
		),

		// teach_by_example
		mcpgo.NewTool("teach_by_example",
			mcpgo.WithDescription("Extract a reusable transform template from an exemplar code snippet by replacing concrete values with parameter placeholders."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Recipe name to save the extracted template as"),
			),
			mcpgo.WithString("description",
				mcpgo.Description("What the template does"),
			),
			mcpgo.WithString("exemplar",
				mcpgo.Required(),
				mcpgo.Description("Example source snippet to templatise"),
			),
			mcpgo.WithString("parameters",
				mcpgo.Required(),
				mcpgo.Description("JSON object mapping parameter names to their concrete values in the exemplar"),
			),
			mcpgo.WithString("also_affects",
				mcpgo.Description("JSON array of additional files or patterns also affected by the template"),
			),
		),

		// add_parameter
		mcpgo.NewTool("add_parameter",
			mcpgo.WithDescription("Add a parameter to a function signature across the codebase."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("function",
				mcpgo.Required(),
				mcpgo.Description("Name of the function to modify"),
			),
			mcpgo.WithString("param_name",
				mcpgo.Required(),
				mcpgo.Description("New parameter name"),
			),
			mcpgo.WithString("param_type",
				mcpgo.Description("Parameter type (for typed languages)"),
			),
			mcpgo.WithString("default_value",
				mcpgo.Description("Default value for the parameter"),
			),
			mcpgo.WithString("position",
				mcpgo.Description("Where to insert: first, last (default), or a 1-based index"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after modifying"),
			),
		),

		// add_field
		mcpgo.NewTool("add_field",
			mcpgo.WithDescription("Add a field to a struct/class and propagate to construction sites: factory function signatures, struct literals, and factory callers."),
			mcpgo.WithString("type_name",
				mcpgo.Required(),
				mcpgo.Description("Name of the struct/class/type to modify"),
			),
			mcpgo.WithString("field_name",
				mcpgo.Required(),
				mcpgo.Description("Name of the new field"),
			),
			mcpgo.WithString("field_type",
				mcpgo.Required(),
				mcpgo.Description("Type of the new field"),
			),
			mcpgo.WithString("default_value",
				mcpgo.Required(),
				mcpgo.Description("Expression to use at construction sites"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after changes"),
			),
		),

		// remove_parameter
		mcpgo.NewTool("remove_parameter",
			mcpgo.WithDescription("Remove a parameter from a function signature across the codebase."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("function",
				mcpgo.Required(),
				mcpgo.Description("Name of the function to modify"),
			),
			mcpgo.WithString("param_name",
				mcpgo.Required(),
				mcpgo.Description("Parameter name to remove"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after modifying"),
			),
		),

		// clone_and_adapt
		mcpgo.NewTool("clone_and_adapt",
			mcpgo.WithDescription("Copy a symbol or code region, apply string substitutions, and insert at a target location. One-shot copy-and-modify without templatisation."),
			mcpgo.WithString("source",
				mcpgo.Required(),
				mcpgo.Description("Symbol name or file:start_line-end_line range to clone"),
			),
			mcpgo.WithString("substitutions",
				mcpgo.Required(),
				mcpgo.Description("JSON object mapping old strings to new strings"),
			),
			mcpgo.WithString("target_file",
				mcpgo.Required(),
				mcpgo.Description("File path where the clone should be inserted"),
			),
			mcpgo.WithString("position",
				mcpgo.Description("Where to insert: end (default), start, or after:<symbol_name>"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after insertion"),
			),
		),

		// hover
		mcpgo.NewTool("hover",
			mcpgo.WithDescription("Query the language server for type/hover information at a position."),
			mcpgo.WithString("file",
				mcpgo.Required(),
				mcpgo.Description("Absolute file path"),
			),
			mcpgo.WithNumber("line",
				mcpgo.Required(),
				mcpgo.Description("Line number (1-based)"),
			),
			mcpgo.WithNumber("column",
				mcpgo.Required(),
				mcpgo.Description("Column number (1-based)"),
			),
		),

		// definition
		mcpgo.NewTool("definition",
			mcpgo.WithDescription("Query the language server for the definition location of a symbol at a position."),
			mcpgo.WithString("file",
				mcpgo.Required(),
				mcpgo.Description("Absolute file path"),
			),
			mcpgo.WithNumber("line",
				mcpgo.Required(),
				mcpgo.Description("Line number (1-based)"),
			),
			mcpgo.WithNumber("column",
				mcpgo.Required(),
				mcpgo.Description("Column number (1-based)"),
			),
		),

		// lsp_references
		mcpgo.NewTool("lsp_references",
			mcpgo.WithDescription("Query the language server for all references to a symbol at a position."),
			mcpgo.WithString("file",
				mcpgo.Required(),
				mcpgo.Description("Absolute file path"),
			),
			mcpgo.WithNumber("line",
				mcpgo.Required(),
				mcpgo.Description("Line number (1-based)"),
			),
			mcpgo.WithNumber("column",
				mcpgo.Required(),
				mcpgo.Description("Column number (1-based)"),
			),
		),

		// diagnostics
		mcpgo.NewTool("diagnostics",
			mcpgo.WithDescription("Query the language server for diagnostics (errors, warnings) in a file. Set format=\"json\" for a structured array of {file, line, column, severity, code, source, message} objects suitable for programmatic consumption (e.g. driving auto_fix)."),
			mcpgo.WithString("file",
				mcpgo.Required(),
				mcpgo.Description("Absolute file path"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default, human-readable) or \"json\" (Diagnostic array)"),
			),
		),

		// teach_invariant
		mcpgo.NewTool("teach_invariant",
			mcpgo.WithDescription("Save a named structural invariant (JSON rule) that can be checked with check_invariants."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Invariant name"),
			),
			mcpgo.WithString("description",
				mcpgo.Description("Human-readable description of what the invariant enforces"),
			),
			mcpgo.WithString("rule",
				mcpgo.Required(),
				mcpgo.Description(`JSON rule object. Example: {"for_each":{"kind":"type","name":"*Config"},"require":[{"has_field":{"name":"Name","type":"string"}}]}`),
			),
		),

		// check_invariants
		mcpgo.NewTool("check_invariants",
			mcpgo.WithDescription("Run all saved structural invariants against the codebase and report violations. Set format=\"json\" to receive a structured array of {source, file, line, column, severity, rule, message} Violation objects suitable for programmatic consumption."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to a specific file or directory"),
			),
			mcpgo.WithString("format",
				mcpgo.Description("Output format: \"text\" (default, human-readable) or \"json\" (Violation array)"),
			),
		),

		// list_invariants
		mcpgo.NewTool("list_invariants",
			mcpgo.WithDescription("List all saved structural invariants."),
		),

		// delete_invariant
		mcpgo.NewTool("delete_invariant",
			mcpgo.WithDescription("Delete a saved structural invariant by name."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Invariant name to delete"),
			),
		),

		// migrate_type
		mcpgo.NewTool("migrate_type",
			mcpgo.WithDescription("Rewrite all usage sites of a type: construction patterns, field/method access, and optionally rename the type. Uses a pattern language with $placeholder captures."),
			mcpgo.WithString("type_name",
				mcpgo.Required(),
				mcpgo.Description("Name of the type to migrate"),
			),
			mcpgo.WithString("rules",
				mcpgo.Required(),
				mcpgo.Description("JSON object with construction, field_access, and/or type_rename rules"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter after migration"),
			),
		),

		// dependency_usage
		mcpgo.NewTool("dependency_usage",
			mcpgo.WithDescription("Analyse dependency usage: import sites, symbols used, call sites, and public API exposure for a given package."),
			mcpgo.WithString("package",
				mcpgo.Required(),
				mcpgo.Description("Import path or module name to analyse"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
		),

		// git_index
		mcpgo.NewTool("git_index",
			mcpgo.WithDescription("Index git commits by parsing their files with Tree-sitter and storing AST nodes in the git index. Enables structural queries over git history."),
			mcpgo.WithString("ref",
				mcpgo.Description("Starting ref (branch, tag, or commit SHA). Defaults to HEAD."),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Maximum number of commits to index (0 = all, default 0)."),
			),
		),

		// git_log
		mcpgo.NewTool("git_log",
			mcpgo.WithDescription("Structured commit history with file-change metadata from the semantic git index."),
			mcpgo.WithString("ref",
				mcpgo.Description("Starting ref (branch, tag, SHA). Default: HEAD"),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Max commits to return. Default: 20"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Filter to commits touching this file path"),
			),
		),

		// git_diff_summary
		mcpgo.NewTool("git_diff_summary",
			mcpgo.WithDescription("Symbol-level diff between two refs — shows added/removed/modified functions and types per file."),
			mcpgo.WithString("base",
				mcpgo.Required(),
				mcpgo.Description("Base ref (branch, tag, SHA)"),
			),
			mcpgo.WithString("head",
				mcpgo.Description("Head ref. Default: HEAD"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Filter to a specific file path"),
			),
		),

		// git_blame_symbol
		mcpgo.NewTool("git_blame_symbol",
			mcpgo.WithDescription("Trace a symbol's history. Returns the commit that introduced it, the commit that last modified its declaration, and (for functions) separate commits for body_last_modified and signature_last_changed — distinguishing whose interface changed vs. whose implementation changed."),
			mcpgo.WithString("path",
				mcpgo.Required(),
				mcpgo.Description("File path containing the symbol"),
			),
			mcpgo.WithString("symbol",
				mcpgo.Required(),
				mcpgo.Description("Symbol name to trace"),
			),
			mcpgo.WithString("ref",
				mcpgo.Description("Starting ref. Default: HEAD"),
			),
		),

		// semantic_diff
		mcpgo.NewTool("semantic_diff",
			mcpgo.WithDescription("Structural AST-level diff between two refs. Detects moves (symbol deleted from one file, added to another), renames (name changed but structure preserved), parameter/return type changes, and key-level changes in data formats (JSON, YAML). Produces richer output than git_diff_summary."),
			mcpgo.WithString("base",
				mcpgo.Required(),
				mcpgo.Description("Base ref (branch, tag, SHA)"),
			),
			mcpgo.WithString("head",
				mcpgo.Description("Head ref. Default: HEAD"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Filter to a specific file path"),
			),
		),

		// api_changelog
		mcpgo.NewTool("api_changelog",
			mcpgo.WithDescription("Generate a markdown API surface changelog between two refs. Lists added/removed/changed public symbols with signature changes, moves, and renames."),
			mcpgo.WithString("base",
				mcpgo.Required(),
				mcpgo.Description("Base ref (tag, branch, SHA) — typically the older release"),
			),
			mcpgo.WithString("head",
				mcpgo.Description("Head ref. Default: HEAD"),
			),
		),

		// teach_equivalence
		mcpgo.NewTool("teach_equivalence",
			mcpgo.WithDescription(`Save a named bidirectional code-pattern pair (e.g. errors.Is(err, X) ↔ err == X). Patterns use the same $placeholder DSL as migrate_type and teach_by_example. Captures bound on the matched side are reused when rewriting to the other side. The optional preferred_direction lets check_equivalences flag the non-preferred form as a violation.`),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Equivalence name (used for apply_equivalence and delete_equivalence)"),
			),
			mcpgo.WithString("left_pattern",
				mcpgo.Required(),
				mcpgo.Description("Left-hand pattern (e.g. \"errors.Is($err, $target)\")"),
			),
			mcpgo.WithString("right_pattern",
				mcpgo.Required(),
				mcpgo.Description("Right-hand pattern (e.g. \"$err == $target\")"),
			),
			mcpgo.WithString("description",
				mcpgo.Description("Human-readable description of what the equivalence captures"),
			),
			mcpgo.WithString("preferred_direction",
				mcpgo.Description("Which side to prefer: \"left\" or \"right\". Omit for no preference."),
			),
		),

		// list_equivalences
		mcpgo.NewTool("list_equivalences",
			mcpgo.WithDescription("List all saved equivalence pairs."),
		),

		// delete_equivalence
		mcpgo.NewTool("delete_equivalence",
			mcpgo.WithDescription("Delete a saved equivalence by name."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Equivalence name to delete"),
			),
		),

		// apply_equivalence
		mcpgo.NewTool("apply_equivalence",
			mcpgo.WithDescription("Rewrite all matches of an equivalence pair in the chosen direction. Produces a unified diff per file gated by the standard apply/undo flow."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Name of the saved equivalence to apply"),
			),
			mcpgo.WithString("direction",
				mcpgo.Required(),
				mcpgo.Description("\"left_to_right\" rewrites left-pattern matches to the right pattern; \"right_to_left\" rewrites the other way"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on changed files"),
			),
		),

		// check_equivalences
		mcpgo.NewTool("check_equivalences",
			mcpgo.WithDescription("Scan the codebase for matches of any equivalence's non-preferred side. Reports each as a violation with file, location, the matched text, and the suggested rewrite. Equivalences with no preferred direction are skipped."),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
		),

		// teach_fix
		mcpgo.NewTool("teach_fix",
			mcpgo.WithDescription(`Save a diagnostic-pattern → fix-action mapping. The diagnostic regex matches against an LSP diagnostic message; named captures (e.g. (?P<pkg>\w+)) are bound and may be referenced in the action via ${pkg}. The action is JSON: either {"recipe": "name", "params": {...}} for a recipe reference, or {"transform": {...}} for an inline transform spec. Confidence "auto" means auto_fix applies the fix automatically; "suggest" means it's reported but not applied.`),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Fix entry name (used for delete_fix and as the catalogue key)"),
			),
			mcpgo.WithString("diagnostic_regex",
				mcpgo.Required(),
				mcpgo.Description(`Regex matched against the diagnostic message. Use Go regexp syntax with named captures, e.g. "imported and not used: \"(?P<pkg>[^\"]+)\""`),
			),
			mcpgo.WithString("action",
				mcpgo.Required(),
				mcpgo.Description(`JSON action spec. Examples: {"recipe":"remove-import","params":{"name":"${pkg}"}} or {"transform":{"kind":"import","name":"${pkg}","action":"remove"}}`),
			),
			mcpgo.WithString("confidence",
				mcpgo.Description(`"auto" (apply automatically) or "suggest" (report only). Default: "suggest"`),
			),
			mcpgo.WithString("description",
				mcpgo.Description("Human-readable description of what the fix does"),
			),
		),

		// list_fixes
		mcpgo.NewTool("list_fixes",
			mcpgo.WithDescription("List all saved diagnostic-fix entries with their regex, confidence, and action."),
		),

		// delete_fix
		mcpgo.NewTool("delete_fix",
			mcpgo.WithDescription("Delete a saved fix entry by name."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Fix name to delete"),
			),
		),

		// migrate_pattern
		mcpgo.NewTool("migrate_pattern",
			mcpgo.WithDescription(`Generalised structural pattern rewriting with import management. Accepts an old_pattern and new_pattern (both using the $placeholder DSL). Captured placeholders bind through. Optional add_import is added to every rewritten file; optional drop_import is removed from each rewritten file iff its symbol is no longer referenced. Differs from apply_equivalence by being one-shot (no taught pair) and by managing imports explicitly.`),
			mcpgo.WithString("old_pattern",
				mcpgo.Required(),
				mcpgo.Description(`Pattern to match, e.g. "fmt.Sprintf($fmt, $args)"`),
			),
			mcpgo.WithString("new_pattern",
				mcpgo.Required(),
				mcpgo.Description(`Replacement pattern, e.g. "newpkg.Format($fmt, $args)"`),
			),
			mcpgo.WithString("add_import",
				mcpgo.Description("Optional import path to add to every rewritten file (e.g. \"newpkg\" for Go, \"newpkg/index\" for TS, \"std::env\" for Rust)"),
			),
			mcpgo.WithString("drop_import",
				mcpgo.Description("Optional import path to drop from each rewritten file iff its symbol is no longer referenced"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on changed files"),
			),
		),

		// extract_to_env
		mcpgo.NewTool("extract_to_env",
			mcpgo.WithDescription("Replace every occurrence of a literal value with an environment-variable read appropriate to the language (Go: os.Getenv, Python: os.environ.get, TS: process.env[VAR], Rust: std::env::var(...).unwrap_or_default(), C++: std::getenv). Also creates or updates .env.example with the key + literal value as documentation, and ensures .env is in .gitignore. Note: ensure the target file imports the relevant module for the env read."),
			mcpgo.WithString("literal",
				mcpgo.Required(),
				mcpgo.Description(`Literal source text to replace, e.g. "\"http://example.com/api\"" — match is exact`),
			),
			mcpgo.WithString("var_name",
				mcpgo.Required(),
				mcpgo.Description("Environment variable name (POSIX-ish: uppercase/digits/underscores, not starting with digit)"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on changed files"),
			),
		),

		// promote_constant
		mcpgo.NewTool("promote_constant",
			mcpgo.WithDescription("Replace every occurrence of a literal value with a reference to a named constant. The constant declaration is generated in idiomatic per-language form (Go: const, Python: UPPER_CASE = ..., TS: const, Rust: const NAME: &str = ..., C++: constexpr auto) and inserted after the file's preamble (package/imports/includes). Idempotent: re-running with the same name+value detects an existing declaration and only rewrites occurrences."),
			mcpgo.WithString("literal",
				mcpgo.Required(),
				mcpgo.Description(`Literal source text to replace, e.g. "\"foo\"" for a string, "42" for a number — match is exact`),
			),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Identifier for the new constant (e.g. DefaultTimeout, MAX_RETRIES)"),
			),
			mcpgo.WithString("path",
				mcpgo.Description("Restrict to files matching this path substring"),
			),
			mcpgo.WithBoolean("format",
				mcpgo.Description("Run the language formatter on changed files"),
			),
		),

		// learn_from_observation
		mcpgo.NewTool("learn_from_observation",
			mcpgo.WithDescription("Infer candidate fix-catalogue entries from a pre/post diagnostic snapshot. Takes pre_diagnostics and post_diagnostics (both JSON arrays from `diagnostics format=json`); diagnostics that disappeared in the post-state become candidate entries. Each candidate has a generalised regex (quoted runs become named captures), a draft suggested name, and a placeholder action JSON the user fills in before calling teach_fix to make it permanent."),
			mcpgo.WithString("pre_diagnostics",
				mcpgo.Required(),
				mcpgo.Description("Pre-edit diagnostic snapshot — a JSON array of Diagnostic objects (typically captured via `diagnostics format=json` before applying changes)"),
			),
			mcpgo.WithString("post_diagnostics",
				mcpgo.Description("Post-edit diagnostic snapshot. Defaults to []; resolved diagnostics are those present in pre but absent from post."),
			),
		),

		// seed_fixes
		mcpgo.NewTool("seed_fixes",
			mcpgo.WithDescription("Install a curated starter catalogue of fix entries for common Go (unused import, missing struct field, return-type mismatch) and TypeScript (TS2304 cannot find name, TS6133 declared but never read, TS2532 possibly undefined) errors. Idempotent: existing entries with the same name are kept (delete them first to overwrite). Auto-confidence entries are known-safe inline transforms; suggest entries describe a recommended fix without applying it."),
		),

		// auto_fix
		mcpgo.NewTool("auto_fix",
			mcpgo.WithDescription(`Convergence loop driving diagnostic-driven fixes. Each iteration: pulls diagnostics for the file, matches each against the saved fix catalogue (taught via teach_fix), applies entries marked confidence="auto", and reports entries marked confidence="suggest". Terminates clean (no diagnostics), stuck (no fixes applied this iteration), or at the iteration limit. Cycle detection: a diagnostic that reappears verbatim after its fix was applied flags the fix as broken. Returns a structured JSON result with per-iteration outcomes, suggestions, and cycle warnings.`),
			mcpgo.WithString("file",
				mcpgo.Required(),
				mcpgo.Description("Absolute file path to drive diagnostics for"),
			),
			mcpgo.WithNumber("max_iterations",
				mcpgo.Description("Stop after this many iterations even if diagnostics remain. Default: 10"),
			),
			mcpgo.WithBoolean("dry_run",
				mcpgo.Description("If true, report what would be applied without modifying any files. Default: false"),
			),
		),

		// apply_multi_root_pr
		mcpgo.NewTool("apply_multi_root_pr",
			mcpgo.WithDescription(`Create per-repo feature branches, commit diffs, push to origin, and open GitHub PRs in a single call. Accepts a list of {root, diff} bundles (typically the output of transform_multi_root) plus PR metadata. Per-repo errors do not abort siblings — partial success is reported in each bundle's "error" field.

Auth: shells out to "gh pr create" — requires "gh auth login" to have been run. Git operations use the "git" CLI and rely on the user's configured credential helper / SSH agent.

Idempotency: if a branch already exists, the diff is committed on top of it. If a PR already exists for the head branch, its URL is returned instead of creating a duplicate.

Templates: branch_template, title_template, body_template, and commit_message support {root} (absolute path) and {repo} (basename) placeholders.`),
			mcpgo.WithString("bundles",
				mcpgo.Required(),
				mcpgo.Description(`JSON array of {root, diff} objects. "root" is the absolute path to the repo working tree; "diff" is a unified diff string (e.g. from transform_multi_root's diffs array, joined with "\n").`),
			),
			mcpgo.WithString("branch_template",
				mcpgo.Required(),
				mcpgo.Description(`Template for the feature branch name, e.g. "sawmill/rename-{repo}". Supports {root} and {repo} placeholders.`),
			),
			mcpgo.WithString("title_template",
				mcpgo.Required(),
				mcpgo.Description(`PR title template, e.g. "chore({repo}): rename Foo to Bar". Supports {root} and {repo}.`),
			),
			mcpgo.WithString("body_template",
				mcpgo.Description(`PR body template. Supports {root} and {repo}. May be empty.`),
			),
			mcpgo.WithString("commit_message",
				mcpgo.Description(`Commit message template. Defaults to "Apply sawmill multi-root transform". Supports {root} and {repo}.`),
			),
		),

		// git_semantic_bisect
		mcpgo.NewTool("git_semantic_bisect",
			mcpgo.WithDescription(`Find the commit where a structural predicate over the AST flipped, without running the code. Binary-searches the first-parent chain between good and bad refs, indexing commits lazily, and returns the flip commit plus the specific structural change that caused it.

The predicate is a JSON object. Supported kinds:
  {"kind":"symbol_exists","name":"Foo"}
  {"kind":"function_has_param","function":"Foo","param":"ctx"}
  {"kind":"type_has_field","type":"Config","field":"Verbose"}

All predicates accept an optional "file" key to restrict evaluation to one path.`),
			mcpgo.WithString("predicate",
				mcpgo.Required(),
				mcpgo.Description("JSON-encoded structural predicate (see tool description)"),
			),
			mcpgo.WithString("good",
				mcpgo.Required(),
				mcpgo.Description("Good ref — commit where the predicate has its expected value"),
			),
			mcpgo.WithString("bad",
				mcpgo.Required(),
				mcpgo.Description("Bad ref — commit where the predicate has its unexpected value (must be a descendant of good)"),
			),
		),

		// teach_concept
		mcpgo.NewTool("teach_concept",
			mcpgo.WithDescription(`Save a named concept entry: a label plus a list of alias terms that should expand into search hits during find_by_concept. Example: name="swipe", aliases=["swipe","gesture","fling","pan","UISwipeGestureRecognizer","GestureDetector"]. Stored concepts shadow built-ins of the same name. Aliases are lowercased and deduplicated on save.`),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Concept name (used as the query lookup key and as one of the aliases)"),
			),
			mcpgo.WithString("aliases",
				mcpgo.Required(),
				mcpgo.Description(`JSON array of alias terms. Each is lowercased; tokens shorter than two characters are dropped. Include platform-specific type names that mean the same thing (e.g. "UISwipeGestureRecognizer", "PanGestureHandler" for "swipe").`),
			),
			mcpgo.WithString("description",
				mcpgo.Description("Human-readable description of what the concept covers"),
			),
		),

		// list_concepts
		mcpgo.NewTool("list_concepts",
			mcpgo.WithDescription("List all stored concept entries plus the built-in concepts that aren't shadowed by a stored entry of the same name."),
		),

		// delete_concept
		mcpgo.NewTool("delete_concept",
			mcpgo.WithDescription("Delete a stored concept by name. Built-ins cannot be deleted; teach a same-named concept to override one."),
			mcpgo.WithString("name",
				mcpgo.Required(),
				mcpgo.Description("Concept name to delete"),
			),
		),

		// find_by_concept
		mcpgo.NewTool("find_by_concept",
			mcpgo.WithDescription(`Concept-level code search. The query is expanded via the stored + built-in concept dictionaries: each whitespace-separated word is looked up as a concept name (e.g. "swipe" → swipe / gesture / fling / pan / UISwipeGestureRecognizer / ...) and unrecognised words fall through as their own aliases. Symbols are ranked by how many distinct aliases hit their evidence (identifier tokens + path tokens + body text); name-token hits score higher than body-only hits.

Complements the discovery tier: find_by_concept matches curated synonym sets against the full symbol body, where search_code does lexical FTS over name/signature/doc and semantic_search does embedding similarity. Reach for it when grep would be a 3-round walk: "find swipe handling", "where do we retry on transient failures", "anything auth-related". For exact symbol lookup use find_symbol; for call sites use find_references.`),
			mcpgo.WithString("query",
				mcpgo.Required(),
				mcpgo.Description(`Free-text concept query. Examples: "swipe", "retry logic", "auth header", "logging".`),
			),
			mcpgo.WithNumber("limit",
				mcpgo.Description("Cap on returned matches after ranking. Default: 20."),
			),
			mcpgo.WithString("scope",
				mcpgo.Description(`Scope filter: "owned" (default, project-local), "all" (include library and ignored), "owned+library", "library". Library/ignored code is excluded by default to keep results focused on the user's codebase.`),
			),
			mcpgo.WithString("format",
				mcpgo.Description(`Output format: "text" (default, human-readable) or "json" (structured array of match objects with score and matched_aliases).`),
			),
		),

		// merge_three_way
		mcpgo.NewTool("merge_three_way",
			mcpgo.WithDescription(`AST-aware three-way merge of (base, ours, theirs) into a single source. Edits that touch disjoint AST declarations always commute (parallel method additions, parallel import additions, format changes alongside logic changes); edits to the same declaration body fall back to a line-level diff3 with git-style conflict markers.

Each side is supplied as either inline content (base_content, ours_content, theirs_content) or a file path (base_path, ours_path, theirs_path). The language adapter is selected from the explicit "language" hint or the "path"/"ours_path" extension.

The tool is stateless — it does not require a parsed model and runs without binding the session via parse(). Callers (rebase bots, multi-root PR flows, mergetool drivers) can invoke it standalone.

Returns JSON: {merged: string, conflicts: [...], stats: {...}, clean: bool}.`),
			mcpgo.WithString("base_content",
				mcpgo.Description("Inline content for the merge base. Required if base_path is not set."),
			),
			mcpgo.WithString("base_path",
				mcpgo.Description("Path to a file containing the merge base. Required if base_content is not set."),
			),
			mcpgo.WithString("ours_content",
				mcpgo.Description("Inline content for ours (local) side."),
			),
			mcpgo.WithString("ours_path",
				mcpgo.Description("Path to a file containing the ours side."),
			),
			mcpgo.WithString("theirs_content",
				mcpgo.Description("Inline content for theirs (remote) side."),
			),
			mcpgo.WithString("theirs_path",
				mcpgo.Description("Path to a file containing the theirs side."),
			),
			mcpgo.WithString("language",
				mcpgo.Description("Language adapter override (py, go, rs, ts, tsx, cpp, java, cs, js, rb, php, kt, swift, c, ...). When omitted, the adapter is inferred from path or ours_path."),
			),
			mcpgo.WithString("path",
				mcpgo.Description("File path used in conflict labels and adapter detection. Optional but recommended."),
			),
			mcpgo.WithString("marker_style",
				mcpgo.Description(`Conflict marker style: "diff3" (default, includes ||||||| base) or "merge" (ours/theirs only).`),
			),
		),

		// behavioural_equiv — migration-fidelity oracle (🎯T51)
		mcpgo.NewTool("behavioural_equiv",
			mcpgo.WithDescription(`Behavioural/trace equivalence oracle for two runnable implementations.

Drives both with a single materialised input tape, reports per-horizon divergence percentiles (p50/p90/p99/max), first-divergence localisation with paired states, and optionally gates acceptance via the Lyapunov split: short-horizon per-step epsilon (p99 ≤ ε) plus long-horizon distributional/qualitative invariants. Bit-exact long-horizon match across engines is explicitly NOT the bar.

NOT semantic_diff (AST structure) and NOT teach_equivalence (syntactic pattern pairs). This tool is runtime behaviour.

GOODHART GUARD: fixes that improve the report MUST trace to a structural divergence in the reference source (different equations, missing constraints, collapsed discrete states). Never constant-tune against the diff merely because a percentile shrinks. Acceptance refuses the tune seed pool — only holdout seeds can certify (mode=accept).

First-slice instance "particle": 1-D box with exponential damping (ref) vs linear drag (port) — the TiltBuggy damper-divergence class in miniature (horizons {1,3,10,30,60,90}). Set port_damping=0.8 (default) for the correct port; 0.6 for a mutant that must fail accept. Custom engines: use the Go package github.com/marcelocantos/sawmill/diffharness (Engine/Tape/Differ interfaces).

Modes: batch (tune-pool report + worst seeds), study (paired replay for one seed), accept (holdout pool + policy gate). Stateless — no parse() required.`),
			mcpgo.WithString("mode",
				mcpgo.Description(`"batch" (default: tune-pool report), "study" (paired replay; requires seed), "accept" (holdout pool + Lyapunov/Goodhart gate).`),
			),
			mcpgo.WithString("instance",
				mcpgo.Description(`Built-in instance. Default/only: "particle" (TiltBuggy-shape demo).`),
			),
			mcpgo.WithNumber("n_scenarios",
				mcpgo.Description("Number of scenarios for batch/accept. Default 200."),
			),
			mcpgo.WithNumber("ticks",
				mcpgo.Description("Ticks (horizon ladder max) per scenario. Default 90."),
			),
			mcpgo.WithNumber("threads",
				mcpgo.Description("Parallel workers for batch/accept. Default GOMAXPROCS."),
			),
			mcpgo.WithNumber("port_damping",
				mcpgo.Description("Particle port linear-drag coefficient. 0.8 = correct (default); 0.6 = biased mutant for mutation checks."),
			),
			mcpgo.WithString("seed",
				mcpgo.Description("Hex (or decimal) scenario seed for mode=study. Copy from batch worst-offenders."),
			),
			mcpgo.WithString("pool",
				mcpgo.Description(`For mode=batch only: "tune" (default) or "holdout". mode=accept always uses holdout.`),
			),
			mcpgo.WithString("format",
				mcpgo.Description(`"text" (default) or "json".`),
			),
		),
	}
}
