# Sawmill Agents Guide

Reference for AI coding agents using Sawmill as an MCP server.

## What Sawmill Does

Sawmill models a codebase as a forest of Concrete Syntax Trees
(Tree-sitter) and exposes structural, multi-language transformations
over MCP. Instead of regenerating large blocks of source code, agents
describe the transformation they want and Sawmill performs the
mechanical rewriting -- producing minimal, diff-friendly changes that
preserve formatting, comments, and whitespace.

Supported languages: Python, TypeScript, JavaScript, Rust, Go, C, C++, Java, C#, Ruby, PHP, Kotlin, Swift, Lua, Protobuf, Zig, Bash/Shell, SQL.

**Capability cards:** do not assume every language has Go/Python-tier support.
Call `languages` with no argument to list all languages, or
`languages(language="bash")` / `languages(language=".proto")` for the full
capability card and caveats (rename quality, add_field availability, merge
tier, generated field numbers, dialect notes).

## Installation

Installation is a **multi-step process**. It is not complete until all
steps succeed — installing the binary alone is not enough.

**Step 1 — Install the binary:**

```bash
brew install marcelocantos/tap/sawmill
```

**Step 2 — Start the background HTTP server:**

```bash
brew services start sawmill
```

This launches `sawmill serve --addr 127.0.0.1:8765`, an HTTP MCP server
on port 8765 that manages parsed codebases and persists state across
sessions. The server starts automatically on login.

**Step 3 — Confirm the server is listening:**

```bash
lsof -iTCP:8765 -sTCP:LISTEN
```

You should see one `sawmill` process. **Do not use `curl`** to probe
the endpoint — MCP only accepts POST requests with a JSON-RPC body, so
plain `curl` returns nothing and reads as "server not ready" when it's
actually fine.

**Step 4 — Register as an MCP server.**

Sawmill speaks the MCP streamable HTTP transport natively at
`http://127.0.0.1:8765/mcp`.

**Claude Code** (one command — global install for all projects):

```bash
claude mcp add --scope user --transport http sawmill http://127.0.0.1:8765/mcp
```

**Grok Build** (writes `~/.grok/config.toml`):

```bash
grok mcp add --transport http sawmill http://127.0.0.1:8765/mcp
```

**Generic MCP client** (e.g. `.mcp.json` in a project, or another
client's config) — every MCP client that supports streamable HTTP can
use the same JSON shape:

```json
{
  "mcpServers": {
    "sawmill": {
      "transport": "http",
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

Stdio-only clients can route through a transparent gateway such as
[mcpbridge](https://github.com/marcelocantos/mcpbridge):

```bash
claude mcp add --scope user sawmill -- mcpbridge http://127.0.0.1:8765/mcp
```

**Step 5 — Restart the agent session.** MCP servers are loaded at
session start — sawmill won't be available until the next session.

**Verification:** After restarting, call the `get_agent_prompt` tool to
confirm end-to-end integration. If it returns this guide, installation
is complete.

## Recommended Workflow

1. **No setup call.** Pass `root=<project dir>` to any tool, or any
   absolute path argument; the session binds to the enclosing
   repository. `parse` still works (a file binds its repository) but is
   never required. Every call first re-reads files changed on disk, so
   edits made with Edit, sed or `git checkout` a moment earlier are in
   the answer.
2. **Find.** `find_references` for uses of a symbol. In Go it is
   answered by gopls, one group per declaration (qualify with
   `pkg.Name` or `Type.Method` to pick one). `query` for structural
   matches, `search_code` for declarations by name or doc.
3. **Transform.** `rename`, `add_parameter`, `remove_parameter`,
   `migrate_pattern`, `rename_file`. Go renames and signature changes
   go through gopls: an ambiguous name is refused with the candidates
   listed rather than renamed everywhere. Previews are summaries (files
   changed, first hunks); pass `diff="full"` for every hunk.
4. **Apply.** `apply(confirm=true)` writes with backups. It refuses,
   writing nothing, if a file would gain a syntax error.
5. **Build.** Run the compiler or tests; `undo` reverts the last apply.

Only one set of pending changes exists at a time. A new transform
replaces any unapplied pending changes.

**Tool surface.** By default the server registers the core set:
`find_references`, `rename`, `add_parameter`, `remove_parameter`,
`migrate_pattern`, `rename_file`, `query`, `search_code`, `find_symbol`,
`languages`, `apply`, `undo`, `parse`. The tools documented below beyond that set need the
server started with `--all-tools` (or `SAWMILL_TOOLS=all`). See
docs/tool-surface.md for why.

## Tool Reference

### Indexing

| Tool | Purpose | Key params |
|---|---|---|
| `parse` | Load/refresh the codebase model | `path` |

### Discovery

| Tool | Purpose | Key params |
|---|---|---|
| `query` | Structural search by node kind | `kind` ("function", "class", "call", "import"), `name` (glob), `file` |
| `find_symbol` | Find definitions by name | `symbol` |
| `find_references` | Find usages by name | `symbol` |
| `search_code` | Full-text search over symbol name, signature, and leading doc; bare terms are auto-prefix-expanded and camelCase/snake_case subwords are individually searchable | `query`, `kind`, `path_glob`, `limit` |
| `semantic_search` | Natural-language hybrid search fusing BM25, vector cosine, and 1-hop graph expansion via reciprocal-rank-fusion; each hit shows `why` (which signals fired) | `query`, `kind`, `path_glob`, `limit` |
| `find_by_concept` | Concept-level search — expands a free-text query (e.g. "swipe", "retry", "auth") through stored + built-in concept dictionaries, then ranks symbols by alias hits across name, path, and full-body tokens. Matches a broader span than `search_code` (whole body vs. name/sig/doc). | `query`, `limit`, `scope`, `format` |
| `teach_concept` | Save a concept entry — a name plus an alias list that `find_by_concept` expands during search. Shadows the built-in concept of the same name. | `name`, `aliases`, `description` |
| `list_concepts` | List taught concepts plus the built-in concepts that aren't shadowed | -- |
| `delete_concept` | Delete a taught concept by name (built-ins cannot be deleted, only shadowed) | `name` |
| `graph_expand` | Walk the symbol reference graph (forward/reverse) over call, type-use, and import-use edges; pass `source` to switch between the syntactic Tree-sitter graph (default) and the LLM-extracted knowledge graph | `symbol`, `direction`, `edge_kind`, `symbol_kind`, `source` |
| `central_symbols` | Rank load-bearing symbols by weighted PageRank over the reference graph | `path_glob`, `kind`, `limit` |
| `index_status` | Per-tier status snapshot: file/vector/summary counts, prompt id, running cost, failure totals | `format` |
| `dependency_usage` | Analyse package imports, symbols used, public API exposure | `package` |

The discovery tools are the load-bearing way to find code: use
`search_code` when you know roughly what you're looking for,
`semantic_search` when you only know it in natural language,
`find_by_concept` when a curated synonym set beats a single query
("swipe" → gesture/pan/fling across whole bodies),
`central_symbols` to orient yourself in an unfamiliar codebase, and
`graph_expand` to chase a symbol up or down its dependency edges (who
calls X, what types does X use). All return CST byte ranges so results
flow directly into the transform tools without re-parsing.

`semantic_search` needs `SAWMILL_EMBED_MODEL` set in the server's
environment (e.g. `SAWMILL_EMBED_MODEL=nomic-embed-text` with Ollama
running locally). Without it, `semantic_search` still works but
silently drops the vector signal — results are then BM25 + graph only,
the same fusion just missing one input.

The semantic graph (`graph_expand source=semantic|both`) is populated
by an opt-in background summariser. Enable it with
`SAWMILL_SUMMARISE=1` (and optionally `SAWMILL_SUMMARY_MODEL=haiku` /
`SAWMILL_SUMMARY_COST_CAP_USD=2.00`). One-line LLM summaries land in
`symbol_summaries` and typed edges land in `kg_edges` (`reads`,
`writes`, `calls`, `throws`, `returns`). Watch progress, running cost,
and failures with `index_status`. Summaries also feed `semantic_search`
— matches that fire from the summary index show `summary` in their
`why` field.

### Transforms

| Tool | Purpose | Key params |
|---|---|---|
| `rename` | Scope-aware rename (Go/Python binding resolution; other langs identifier-query match). Optional `offset` or `line`+`column` anchors a specific binding | `from`, `to`, optional `path`, `offset`, `line`, `column`, `format` |
| `transform` | Match/act structural transform | See below |
| `transform_batch` | Multiple transforms in sequence | `transforms` (array) |
| `codegen` | JavaScript program against the codebase | `program` |
| `add_parameter` | Add a parameter to a function | `function`, `param_name`, `param_type`, `position` |
| `remove_parameter` | Remove a parameter from a function | `function`, `param_name` |
| `rename_file` | Rename a file and update all imports | `from`, `to` |
| `add_field` | Adds a field and updates factories, literals, and factory call sites where the adapter supports it. Go: keyed initializer syntax; appending to literals with existing elements can produce invalid mixed positional/keyed composites. Python and SQL: best-effort; verify before apply. Bash: unsupported (`languages` card). | `type_name`, `field_name`, `field_type`, `default_value` |
| `clone_and_adapt` | Copy a symbol with string substitutions | `source`, `substitutions`, `target_file` |
| `migrate_type` | Rewrite all usage sites of a type | `type_name`, `rules` |
| `promote_constant` | Replace every occurrence of a literal with a named constant; declares it in idiomatic per-language form | `literal`, `name`, `path`, `format` |
| `extract_to_env` | Replace a literal with an env-var read (os.Getenv / os.environ.get / process.env / std::getenv); scaffold .env.example + .gitignore | `literal`, `var_name`, `path`, `format` |
| `migrate_pattern` | Generalised pattern rewriting with import management (add the new symbol's import; drop the old one if unused) | `old_pattern`, `new_pattern`, `add_import`, `drop_import`, `path`, `format` |

### Teaching

| Tool | Purpose | Key params |
|---|---|---|
| `teach_by_example` | Extract a reusable template from exemplar code | `name`, `exemplar`, `parameters` |
| `teach_recipe` | Define a named transform sequence | `name`, `params`, `steps` |
| `instantiate` | Create code from a taught recipe | `recipe`, `params` |
| `teach_convention` | Define an enforceable project rule | `name`, `check_program` |
| `check_conventions` | Scan for convention violations | `path` |
| `teach_fix` | Save a diagnostic-pattern → fix-action mapping (regex with named captures + recipe or transform; auto/suggest confidence) | `name`, `diagnostic_regex`, `action`, `confidence` |
| `auto_fix` | Convergence loop: pull diagnostics → match the catalogue → apply auto fixes / report suggestions / detect cycles. Returns structured per-iteration JSON | `file`, `max_iterations`, `dry_run` |
| `seed_fixes` | Install the curated starter catalogue (Go + TypeScript common errors). Idempotent — preserves user customisations | -- |
| `learn_from_observation` | Infer candidate fix entries from a pre/post diagnostic snapshot — the resolved diagnostics become draft regex+action stubs the user can promote via `teach_fix` | `pre_diagnostics`, `post_diagnostics` |
| `list_fixes` | List all saved fix entries | -- |
| `delete_fix` | Delete a saved fix entry by name | `name` |
| `teach_equivalence` | Save a bidirectional code-pattern pair (e.g. `errors.Is(err, X) ↔ err == X`) | `name`, `left_pattern`, `right_pattern`, `preferred_direction` |
| `apply_equivalence` | Rewrite all matches of an equivalence in the chosen direction (`left_to_right` or `right_to_left`); produces a diff preview | `name`, `direction`, `path`, `format` |
| `check_equivalences` | Scan the codebase for matches of any equivalence's non-preferred side; reports as violations | `path` |
| `list_equivalences` | List all saved equivalence pairs | -- |
| `delete_equivalence` | Delete a saved equivalence by name | `name` |
| `list_recipes` | List all taught recipes | -- |
| `list_conventions` | List all taught conventions | -- |

### Structural Invariants

| Tool | Purpose | Key params |
|---|---|---|
| `teach_invariant` | Define a structural rule (JSON) for types/functions | `name`, `rule` |
| `check_invariants` | Scan for invariant violations | `path` |
| `list_invariants` | List all taught invariants | -- |
| `delete_invariant` | Remove an invariant | `name` |

### LSP (when language servers are available)

| Tool | Purpose | Key params |
|---|---|---|
| `hover` | Type info at a position | `file`, `line`, `column` (1-based) |
| `definition` | Go to definition | `file`, `line`, `column` |
| `lsp_references` | Find all references via LSP | `file`, `line`, `column` |
| `diagnostics` | Get compile errors/warnings (set `format=json` for structured `{file, line, column, severity, code, source, message}` array) | `file`, `format` |

### Git History

| Tool | Purpose | Key params |
|---|---|---|
| `git_log` | Structured commit history with file-change metadata | `ref`, `limit`, `path` |
| `git_diff_summary` | Symbol-level diff (added/removed/modified) between two refs | `base`, `head`, `path` |
| `git_blame_symbol` | Find which commit last modified or introduced a symbol | `path`, `symbol`, `ref` |
| `git_index` | Index commit history for structural queries | `ref`, `limit` |
| `semantic_diff` | Structural AST diff — detects moves, renames, signature changes, key-level data format changes | `base`, `head`, `path` |
| `api_changelog` | Markdown API surface changelog between two refs | `base`, `head` |
| `git_semantic_bisect` | Find the commit where a structural predicate flipped (binary search, no code execution) | `predicate` (JSON), `good`, `bad` |
| `behavioural_equiv` | **Behavioural/trace** equivalence of two runnable implementations (not AST `semantic_diff` / not pattern `teach_equivalence`). Per-horizon percentiles, first-divergence localisation, Lyapunov-bounded accept. **Stateless** — no `parse` required. **Goodhart guard:** fixes must cite structural reference divergences — never constant-tune against the diff. | `mode` (batch/study/accept), `instance` (particle), `n_scenarios`, `ticks`, `threads`, `port_damping`, `seed`, `pool` (tune/holdout), `format` |

### Multi-repo orchestration

| Tool | Purpose | Key params |
|---|---|---|
| `transform_multi_root` | Run an ordered list of transforms across multiple project roots in a single call; returns per-root diff bundles. Does not modify any session's pending state | `roots` (JSON array of absolute paths), `transforms` (JSON array, same shape as `transform_batch`), `format` |
| `apply_multi_root_pr` | Take per-root `{root, diff}` bundles (typically from `transform_multi_root`), create per-repo feature branches, commit, push, and open PRs via `git`/`gh`. Per-repo errors do not abort siblings; idempotent on existing branches/PRs | `bundles`, `branch_template`, `title_template`, `body_template`, `commit_message` (templates support `{root}` and `{repo}` placeholders) |

### Merge

| Tool | Purpose | Key params |
|---|---|---|
| `merge_three_way` | AST-aware three-way merge of (base, ours, theirs). Edits that touch disjoint declarations always commute (parallel method additions, parallel imports, format vs logic). True body conflicts fall through to git-style markers. **Stateless** — does not require `parse` first; safe to call before binding the session | one of `base_content`/`base_path`, one of `ours_content`/`ours_path`, one of `theirs_content`/`theirs_path`, optional `language` (`py`/`go`/...), optional `path` (used in conflict labels and adapter inference), optional `marker_style` (`diff3` default, or `merge`) |

Returns JSON `{merged, conflicts: [...], stats, clean}`. AST-level
resolution covers Python and Go today; other languages fall through to
a whole-file diff3.

The same engine ships as two CLI subcommands for direct git
integration — see the README's "Git merge integration" section.
`sawmill merge` plugs in as a `git mergetool` driver; `sawmill
merge-driver` plugs in as a `[merge "sawmill"] driver = ...` entry
gated by `.gitattributes`. Both are useful in agent rebase/PR
workflows: chain `merge_three_way` with `apply_multi_root_pr` for
fully-automated cross-repo rebases.

### Application

| Tool | Purpose | Key params |
|---|---|---|
| `apply` | Write pending changes to disk | `confirm: true` |
| `undo` | Revert the last apply | -- |
| `languages` | List language support, or detail one language's capability card and caveats | optional `language` (id/name/ext), optional `format` |

## The `transform` Tool

The `transform` tool combines orthogonal matching and action
strategies.

**Matching** (pick one):
- Abstract: `kind` + optional `name` (glob) + optional `file`
- Raw Tree-sitter query: `raw_query` + optional `capture`

**Action** (pick one):
- Declarative `action` with `code`/`before`/`after`:
  - `"replace"` -- replace matched node with `code`
  - `"wrap"` -- wrap with `before`/`after`
  - `"unwrap"` -- remove wrapper, keep contents
  - `"prepend_statement"` / `"append_statement"` -- inject `code`
  - `"remove"` -- delete the matched node
  - `"replace_name"` -- rename just the identifier
  - `"replace_body"` -- replace just the body
- JavaScript `transform_fn`: receives a node, returns modified node,
  string, or null

### `transform_fn` node object

Properties: `kind`, `name`, `text`, `body`, `parameters`, `file`,
`startLine`, `endLine`, `startByte`, `endByte`.

Mutation methods: `replaceText(text)`, `replaceBody(body)`,
`replaceName(name)`, `remove()`, `insertBefore(code)`,
`insertAfter(code)`.

Structural navigation: `fields()`, `methods()`, `method(name)`,
`returnType()`.

Semantic mutations: `addField(name, type, doc?)`,
`addMethod(name, params, returnType, body, doc?)`.

### Examples

Rename all functions matching a glob:
```json
{
  "kind": "function",
  "name": "get_*",
  "action": "replace_name",
  "code": "fetch_${1}"
}
```

Add logging to every function via JS:
```json
{
  "kind": "function",
  "transform_fn": "node.insertBefore('console.log(\"entering ' + node.name + '\");'); return node;"
}
```

## The `codegen` ctx API

The `codegen` tool executes a JavaScript program with a global `ctx`
object. Use it for coordinated multi-file edits that go beyond
pattern matching.

### Query methods

| Method | Returns | Description |
|---|---|---|
| `ctx.findFunction(name)` | node[] | Find function definitions by exact name |
| `ctx.findType(name)` | node[] | Find type/class definitions by exact name |
| `ctx.query({kind, name, file})` | node[] | General query; `name` supports `*` globs |
| `ctx.references(name)` | node[] | Find call sites for a function |
| `ctx.files` | string[] | All file paths in the codebase |
| `ctx.readFile(path)` | string or null | Read file contents |

### Edit methods

| Method | Description |
|---|---|
| `ctx.addFile(path, content)` | Create a new file |
| `ctx.editFile(path, startByte, endByte, replacement)` | Raw byte-range edit |
| `ctx.addImport(filePath, importPath)` | Insert a language-appropriate import at file top |
| `ctx.genField(langId, name, type)` | Generate a field declaration string |
| `ctx.genMethod(langId, name, params, returnType, body)` | Generate a method declaration string |

### LSP methods (available when `ctx.hasLsp` is true)

| Method | Returns | Description |
|---|---|---|
| `ctx.typeOf(file, line, col)` | string or null | Hover/type info (1-based line/col) |
| `ctx.definition(file, line, col)` | {file, line, column}[] | Go to definition |
| `ctx.lspReferences(file, line, col)` | {file, line, column}[] | Find references |
| `ctx.diagnostics(file, text?)` | diagnostic[] | Compile errors/warnings |

### Node objects

Nodes returned by query methods have the same properties and mutation
methods as `transform_fn` nodes (see above). Calling mutation methods
on a node queues edits that are collected when the program finishes.

### Example

Add a `toString` method to every class that has a `name` field:

```javascript
var types = ctx.query({kind: "type"});
for (var i = 0; i < types.length; i++) {
    var t = types[i];
    var fields = t.fields();
    var hasName = false;
    for (var j = 0; j < fields.length; j++) {
        if (fields[j].name === "name") hasName = true;
    }
    if (hasName && !t.method("toString")) {
        t.addMethod("toString", "", "String",
            "return this.name;");
    }
}
```

## The `migrate_type` Tool

The `migrate_type` tool rewrites all usage sites of a type based on
declarative rules. It uses a pattern language with `$placeholder`
captures.

**Rules** (JSON object):

- `construction`: Rewrite struct literals and constructor calls.
  - `old`: Pattern to match (e.g. `"EqArgs{Eq: $eq, Hash: $hash}"`)
  - `new`: Replacement (e.g. `"NewDefaultEqOps($eq, $hash)"`)
- `field_access`: Map of old access patterns to new ones. `$` represents
  the instance variable.
  - `"$.Eq($a, $b)"` → `"$.Equal($a, $b)"`
  - `"$.FullHash"` → `"$.IsFullHash()"`
- `type_rename`: Optional new type name (string).

**Example:**
```json
{
  "type_name": "EqArgs",
  "rules": "{\"construction\":{\"old\":\"EqArgs{Eq: $eq, Hash: $hash}\",\"new\":\"NewDefaultEqOps($eq, $hash)\"},\"field_access\":{\"$.Eq($a, $b)\":\"$.Equal($a, $b)\"},\"type_rename\":\"EqOps\"}"
}
```

## Structural Invariants

Invariants are declarative rules that check structural properties of
code entities (types, functions). They are stored alongside recipes and
conventions and persist across sessions.

**Rule format** (JSON):

```json
{
  "for_each": {"kind": "type", "name": "*Config"},
  "require": [
    {"has_field": {"name": "Name"}},
    {"has_method": {"name": "Validate"}}
  ]
}
```

- `for_each.kind`: `"type"` or `"function"`
- `for_each.name`: glob pattern (`*` matches anything)
- `for_each.implementing`: optional interface name (requires LSP)
- `require`: list of assertions — `has_field` (with optional `type`)
  or `has_method` (with optional `returns`)

## Structured Output for Programmatic Consumers

`check_conventions`, `check_invariants`, and `query` all support a
`format` parameter. The default `"text"` returns the human-readable
prose unchanged. Setting `format: "json"` returns a structured array
suitable for orchestrators that need machine-readable diagnostics.

**Violation schema** (returned by check_conventions and check_invariants):

```jsonc
{
  "source":   "convention:no-bare-except"  | "invariant:config-needs-name",
  "file":     "src/foo.go",
  "line":     42,                  // 1-based; omitted if zero
  "column":   10,                  // 1-based; omitted if zero
  "severity": "error" | "warning", // defaults to "error"
  "rule":     "no-bare-except",    // short stable identifier
  "message":  "use specific exception",
  "snippet":      "except:",       // optional source excerpt
  "suggested_fix": "except Exception:"  // optional rewrite
}
```

**QueryMatch schema** (returned by query):

```jsonc
{
  "file":    "src/foo.go",
  "line":    7,
  "column":  3,
  "kind":    "function_definition",  // raw tree-sitter node type
  "name":    "Foo",                  // identifier if applicable
  "snippet": "def Foo(): ..."
}
```

**Convention check programs** can return either an array of plain
strings (legacy contract — strings become `Violation.Message`) or an
array of structured objects matching the Violation schema above.
Sawmill normalises both into the same JSON output:

```javascript
// Legacy: just messages.
return ["unused import in main.py", "TODO: cleanup"];

// New: full structured violations.
return [{
  file: "src/foo.go",
  line: 42, column: 10,
  severity: "warning",
  rule: "no-bare-except",
  message: "use specific exception",
  suggested_fix: "except Exception:"
}];
```

**Worked example — orchestrator consuming the JSON output:**

```python
import json, subprocess
out = subprocess.check_output([
    "claude", "mcp", "call", "sawmill", "check_invariants",
    "--arg", "format=json",
])
violations = json.loads(out)
for v in violations:
    print(f"{v['source']}: {v['file']}:{v['line']}: {v['message']}")
    if v.get("suggested_fix"):
        # Hand off to an automated fix flow.
        ...
```

## Tips and Gotchas

- **Always `parse` first.** Almost every tool requires the codebase
  model to be loaded. Call `parse` once at the start of a session.
  Exceptions that are **stateless** (no `parse`): `merge_three_way`,
  `behavioural_equiv`, and `languages`.

- **Scope-aware `rename` (Go/Python).** Without `offset` or `line`+
  `column`, rename targets module/package-level bindings of `from`
  (plus free refs); shadowed locals and other independent same-named
  bindings are left alone. When multiple nested bindings of the name
  exist and no anchor is given, rename is a deliberate **no-op** —
  pass a byte `offset` (preferred) or 1-based `line`+`column` on a use
  or definition to select the binding. Other languages still match by
  identifier text via the adapter query.

- **`behavioural_equiv` is a migration-fidelity oracle**, not a
  syntactic rewrite. Modes: `batch` (percentiles × horizon), `study`
  (paired states + first-divergence), `accept` (ε step bounds +
  long-horizon distributional gates). Use `pool=holdout` for acceptance;
  tune-pool batches are refused by policy (Goodhart guard). First-slice
  demo instance is `particle` (`port_damping=0.8` correct / `0.6`
  systematically biased).

- **One pending changeset at a time.** Calling a transform tool
  replaces any unapplied pending changes. Apply or discard before
  running the next transform.

- **Diffs are previews, not writes.** Nothing touches disk until you
  call `apply` with `confirm: true`.

- **Backup/undo is per-apply.** Each `apply` creates backups. `undo`
  reverts only the most recent apply.

- **Use `format: true` sparingly.** It runs the language formatter
  (rustfmt, gofmt, etc.) on changed files. Useful for generated code,
  but adds latency.

- **`path` scoping.** Omit `path` to search the whole parsed tree.
  A value is a substring of the stored file path, not a directory
  walk.

- **JS runtime is ES5.** The embedded QuickJS engine runs ES5
  JavaScript. Use `var`, not `let`/`const`. Use `function(){}`, not
  arrow functions.

- **Conventions are a separate tool.** JavaScript checks you run
  with `check_conventions`. `apply` does not run them and does not
  block on them.

- **Recipes persist across sessions.** Taught recipes and conventions
  are stored in SQLite and survive server restarts. Use `list_recipes`
  and `list_conventions` to see what already exists.

- **LSP is optional.** Structural queries (`query`, `find_symbol`,
  `find_references`) work without LSP. The `hover`, `definition`,
  `lsp_references`, and `diagnostics` tools require running language
  servers. Check `ctx.hasLsp` in codegen programs.

- **Node byte offsets are into original source.** When using
  `ctx.editFile` with raw byte ranges, the offsets refer to the
  original (pre-edit) source. Multiple edits to the same file are
  resolved by Sawmill -- do not adjust offsets yourself.

- **`transform_batch` for atomic multi-step edits.** When you need
  several transforms to land together (e.g., rename + add import),
  use `transform_batch` so they share a single pending changeset and
  a single `apply`.

- **Invariants persist like recipes.** Taught invariants survive server
  restarts. Use `list_invariants` to see what exists, `delete_invariant`
  to remove.

- **`migrate_type` is for type-level refactoring.** When changing a
  type's shape (renaming fields, changing constructors, converting
  field access to method calls), use `migrate_type` instead of manual
  `transform` calls. It handles construction sites, field access
  patterns, and type renaming in one operation.

- **`dependency_usage` for impact analysis.** Before upgrading or
  removing a dependency, call `dependency_usage` to see every import
  site, which symbols are used, and whether the dependency leaks into
  public APIs.

- **Indexing scopes (owned/library/ignored).** Sawmill classifies each
  file into one of three scopes at index time. Owned files (project
  source tracked by git) are fully indexed including call sites.
  Library files (under `node_modules/`, `vendor/`, `third_party/`,
  `Pods/`, `deps/`, etc.) are indexed at the API surface only —
  declarations, types, methods, fields — without call sites, and
  their source is not cached. Ignored files (build outputs like
  `Library/`, `Builds/`, `il2cppOutput/`, `target/`, `dist/`, hidden
  dirs, gitignored non-source) are not walked. `find_references`
  defaults to owned-scope hits only; pass `include_libraries: true`
  to widen the search. Override defaults per project with
  `.sawmill/scopes.yaml` (sections: `owned`, `library`, `ignored`,
  each a list of gitignore-style globs).

  Library files are indexed but **not watched**. On macOS the file
  watcher costs one OS file descriptor per watched file, and dependency
  trees hold most of a repo's files while changing far less often than
  project source, so watching them once put a daemon at the
  per-process descriptor ceiling and made the server unreachable.
  The practical consequence: edit something under `node_modules/` (or
  another library path) and the index will not refresh on its own —
  call `parse` again to pick it up. Owned files still update live.
