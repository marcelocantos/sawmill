// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// The default tool surface is small (🎯T120). In the 60 days to 2026-12-13,
// agents called 10 of sawmill's 68 tools at all; 58 had no calls, including
// every LSP, git-history, recipe, convention, invariant, equivalence, fix,
// concept, merge and bisect tool (see docs/tool-surface.md). Fifty-seven
// kilobytes of schemas for tools nobody calls cost every session context and
// bury the few that matter. The core set below is what an agent editing code
// reaches for; the rest stay available behind SAWMILL_TOOLS=all or
// `sawmill serve --all-tools`.

// CoreTools are the tools registered by default, in the order an agent meets
// them.
var CoreTools = []string{
	"find_references",
	"rename",
	"add_parameter",
	"remove_parameter",
	"migrate_pattern",
	"rename_file",
	"query",
	"search_code",
	"find_symbol",
	"languages",
	"apply",
	"undo",
	"parse",
}

// AllToolsEnv names the environment variable that, set to "all", registers
// every tool instead of CoreTools.
const AllToolsEnv = "SAWMILL_TOOLS"

// AllToolsEnabled reports whether the full tool surface is requested.
func AllToolsEnabled() bool { return os.Getenv(AllToolsEnv) == "all" }

// coreDescriptions replace the stock descriptions of the core tools. Each
// opens with when to choose the tool over rg, sed or a plain edit, and says
// what it cannot do.
var coreDescriptions = map[string]string{
	"find_references": "References to a symbol, resolved by type rather than by text. Prefer it to rg when the name is ambiguous or reached through a qualifier or receiver (pkg.Func, s.Method()). " +
		"Go: answered by gopls, one group per declaration the name denotes, so backup.DefaultDir and endpoint.DefaultDir stay apart; qualify the symbol (pkg.Name, Type.Method) to pick one. " +
		"Other languages: call sites matched by name, which can include same-named functions elsewhere.",
	"rename": "Rename a declaration and every use of it. Prefer it to sed when the name is not unique or is used through qualifiers. " +
		"Go: done by gopls; an ambiguous name is refused with the candidates listed, and locals need path (one file) plus line and column. " +
		"Python: scope-aware. Other languages: identifier text matching. Previews; call apply to write.",
	"add_parameter": "Add a parameter to a function and its call sites. Prefer it to hand edits when there are many callers. " +
		"Go: gopls finds every call; param_type and default_value are required, and default_value is the argument written at each call (Go has no default parameters); references that are not calls are listed for hand fixing. " +
		"Other languages: declaration only, in that language's syntax, with default_value as the signature default where the language has one. Previews; call apply to write.",
	"remove_parameter": "Remove a parameter from a function declaration. Declaration only: call sites are not changed, so the compiler will point at them. Previews; call apply to write.",
	"migrate_pattern": "Rewrite every match of a structural pattern, e.g. old_pattern=\"os.IsNotExist($e)\" new_pattern=\"errors.Is($e, fs.ErrNotExist)\". Prefer it to sed when matches span nested expressions or several lines. " +
		"add_import takes one path or a list. In Go files the import block is edited properly and imports the rewrite left unused are removed (goimports). Previews; call apply to write.",
	"rename_file": "Move a file and update the import/include paths that name it. Previews; call apply to write.",
	"query":       "Find AST nodes by kind and name, or by a raw Tree-sitter query. Prefer rg for plain text; use this when the match is structural (all calls to X, all functions named *Handler). Does not modify files.",
	"search_code": "Ranked full-text search over declarations: names, signatures and doc comments, with camelCase/snake_case subwords. Use it to find where something is defined when you do not know its exact name; rg is better for exact text.",
	"find_symbol": "Where a symbol is declared, by exact name, from the index. Use it to jump to a definition you can name; search_code is for partial names and doc text.",
	"languages":   "Which languages sawmill supports and how well: rename quality, add_field availability, merge tier, caveats. Call it before relying on a verb in a language other than Go or Python.",
	"apply":       "Write the pending preview to disk, with backups for undo. Refuses, writing nothing, if any file would gain a syntax error.",
	"undo":        "Restore the files changed by the last apply from its backups.",
	"parse":       "Optional. Bind this session to a project (a directory, or any file in it, which binds its repository). Every tool also takes root, or binds from an absolute path argument, so parse is never required.",
}

// diffTools are the tools whose output is a preview with diffs.
var diffTools = map[string]bool{
	"rename": true, "add_parameter": true, "remove_parameter": true, "migrate_pattern": true,
	"rename_file": true, "transform": true, "transform_batch": true, "codegen": true,
	"clone_and_adapt": true, "add_field": true, "migrate_type": true, "apply_equivalence": true,
	"promote_constant": true, "extract_to_env": true, "instantiate": true,
}

// decorate adds the arguments every tool shares and the core descriptions.
func decorate(tools []mcpgo.Tool) []mcpgo.Tool {
	for i := range tools {
		t := &tools[i]
		if d, ok := coreDescriptions[t.Name]; ok {
			t.Description = d
		}
		if t.InputSchema.Properties == nil {
			t.InputSchema.Properties = map[string]any{}
		}
		if _, ok := t.InputSchema.Properties["root"]; !ok {
			t.InputSchema.Properties["root"] = map[string]any{
				"type":        "string",
				"description": "Project directory to work in (or any path inside it; its repository is used). Optional when an argument is already an absolute path or the session is bound.",
			}
		}
		if diffTools[t.Name] {
			t.InputSchema.Properties["diff"] = map[string]any{
				"type":        "string",
				"description": "Preview detail: \"summary\" (default: files changed and the first few hunks), \"full\" (every hunk) or \"none\" (counts only).",
			}
		}
		if t.Name == "find_references" {
			t.InputSchema.Properties["path"] = map[string]any{
				"type":        "string",
				"description": "Restrict to declarations and call sites in files whose path contains this substring.",
			}
			t.InputSchema.Properties["symbol"] = map[string]any{
				"type":        "string",
				"description": "Symbol name; in Go it may be qualified: pkg.Name, Type.Method or pkg.Type.Method.",
			}
		}
		if t.Name == "query" {
			t.InputSchema.Properties["exported"] = map[string]any{
				"type":        "boolean",
				"description": "Keep only names starting with an upper-case letter (Go's exported rule).",
			}
			t.InputSchema.Properties["full_text"] = map[string]any{
				"type":        "boolean",
				"description": "Return each match's whole text instead of its first line.",
			}
			t.InputSchema.Properties["undocumented"] = map[string]any{
				"type":        "boolean",
				"description": "Keep only matches with no comment on the line directly above (no doc comment). With kind=function and exported=true this audits undocumented exported functions.",
			}
		}
		if t.Name == "migrate_pattern" {
			t.InputSchema.Properties["add_import"] = map[string]any{
				"description": "Import path, or a list of them (array, or comma-separated string), to add to every rewritten file, e.g. [\"errors\", \"io/fs\"].",
				"anyOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
			}
		}
	}
	return tools
}

// CoreDefinitions returns the definitions of CoreTools only.
func CoreDefinitions() []mcpgo.Tool {
	want := map[string]bool{}
	for _, n := range CoreTools {
		want[n] = true
	}
	var out []mcpgo.Tool
	for _, t := range Definitions() {
		if want[t.Name] {
			out = append(out, t)
		}
	}
	return out
}
