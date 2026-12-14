# Sawmill

Sawmill is an MCP server that models a codebase as a forest of Concrete
Syntax Trees and exposes safe, programmable, multi-language structural
transformations to AI coding agents.

Agents request refactoring operations — renames, signature changes,
structural rewrites — and Sawmill does the mechanical rewriting
deterministically, producing minimal, git-diff-friendly changes that
preserve formatting, comments, and whitespace. In Go, names are resolved
by gopls, so a rename or reference search follows packages and types, not
text.

## Features

- **Multi-language**: Python, TypeScript, JavaScript, Rust, Go, C, C++, Java, C#, Ruby, PHP, Kotlin, Swift, Lua, Protobuf, Zig, Bash/Shell, SQL via Tree-sitter
- **MCP server**: Streamable HTTP MCP on `127.0.0.1:8765` (stdio clients use a gateway such as [mcpbridge](https://github.com/marcelocantos/mcpbridge))
- **Persistent daemon**: `brew services start sawmill` keeps one process sharing parsed state across sessions
- **Code discovery**: Full-text (`search_code`), natural-language hybrid
  retrieval fusing BM25 + vector embeddings + graph (`semantic_search`),
  curated concept search (`find_by_concept`), a typed reference graph
  (`graph_expand`), and PageRank symbol ranking (`central_symbols`) — all
  returning precise CST ranges. Optional LLM-distilled summaries and
  knowledge-graph edges layer on top
- **Structural transforms**: Scope-aware rename (Go/Python binding resolution with optional position anchors), query, match/act with declarative actions or JavaScript transform functions
- **Behavioural equivalence**: `behavioural_equiv` drives two implementations on a shared input tape and reports per-horizon divergence (migration-fidelity oracle; not AST `semantic_diff`)
- **Teach by example**: Point at existing code, name the variable parts,
  get a reusable template
- **Conventions**: JavaScript checks you run with `check_conventions`.
  `apply` does not run them and does not block on them
- **Code generation**: JavaScript programs with a rich `ctx` API for
  coordinated multi-file edits
- **Safe by default**: Diff preview before every write, backup/undo on
  every apply
- **LSP integration**: Optional language server queries for type info,
  go-to-definition, references, and diagnostics (gopls, pyright, etc.)
- **Structural invariants**: Declarative rules that assert properties of
  types and functions — checked across the codebase
- **Dependency analysis**: Impact analysis showing where a package is
  imported, which symbols are used, and public API exposure
- **Type migration**: Rewrite construction patterns, field access, and
  type names across a codebase with a pattern language
- **AST-aware merge**: Three-way merge that resolves edits which don't
  overlap structurally (parallel method additions, parallel imports,
  format vs logic). Drops in as a `git mergetool` / merge driver for
  Python and Go.

## Quick start

Give your AI coding agent this prompt:

```
Install sawmill from https://github.com/marcelocantos/sawmill — brew
install, start the service, register it as an MCP server, and restart
the session. Follow the agents-guide.md in the repo.
```

## Installation

### 1. Install the binary

**Homebrew** (macOS / Linux):

```bash
brew install marcelocantos/tap/sawmill
```

**From source** (requires Go 1.26+):

```bash
git clone https://github.com/marcelocantos/sawmill.git
cd sawmill/go
go build -o sawmill ./cmd/sawmill
```

### 2. Start the background service

```bash
brew services start sawmill
```

This launches `sawmill serve --addr 127.0.0.1:8765`, the HTTP MCP
server. It starts automatically on login and persists parsed state
across sessions.

On the development host, run `launchd/install.sh` from a Sawmill checkout
after installing the formula. The installer stops the Homebrew service,
renders the tracked LaunchAgent `com.marcelocantos.sawmill` into
`~/Library/LaunchAgents`, and starts the Homebrew Sawmill binary under launchd
on the same address. Check it with
`launchctl print gui/$(id -u)/com.marcelocantos.sawmill`; restart it with
`launchctl kickstart -k gui/$(id -u)/com.marcelocantos.sawmill`.

Confirm it's listening:

```bash
lsof -iTCP:8765 -sTCP:LISTEN
```

(Don't probe with `curl`. MCP only accepts POST + JSON-RPC, so a plain
GET returns nothing — easy to mistake for "not running".)

### 3. Register the MCP server

**Claude Code** (one command — installs globally for all projects):

```bash
claude mcp add --scope user --transport http sawmill http://127.0.0.1:8765/mcp
```

This writes the server entry to `~/.claude.json`. Restart Claude Code
to pick up the new server.

**Other MCP clients** — every client that supports streamable HTTP can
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

Stdio-only clients can route through a transparent gateway like
[mcpbridge](https://github.com/marcelocantos/mcpbridge):

```bash
claude mcp add --scope user sawmill -- mcpbridge http://127.0.0.1:8765/mcp
```

### 4. Verify

In a new session, call the `get_agent_prompt` tool. If it returns the
agents guide, installation is complete.

## Architecture

```
AI Agent ──HTTP──▶ sawmill serve (HTTP MCP server, port 8765)
                       │
                       ├─ CodebaseModel (per project)
                       │    ├─ Forest (Tree-sitter CSTs)
                       │    ├─ Store (SQLite)
                       │    └─ Watcher (fsnotify)
                       ├─ GitIndex (lazy AST snapshots per commit)
                       └─ MCP Server (13 core tools, 68 with --all-tools)
```

- `sawmill serve` is the HTTP MCP server, listening on `127.0.0.1:8765`
  (overridable with `--addr`). Started by `brew services start sawmill`.
  Diagnostics (pprof) listen on `127.0.0.1:8766` unless `--debug-addr`
  is empty.
- Each MCP session runs in its own handler with per-session pending
  changes/backups; sessions targeting the same project root share a
  model via the internal model pool. Source and symbols stay in SQLite.
  Trees are parsed on demand and kept in a bounded LRU, not resident
  for every file.
- Stdio-only MCP clients connect through a transparent gateway such as
  [mcpbridge](https://github.com/marcelocantos/mcpbridge).

## MCP tools

68 tools, grouped by purpose. By default the server registers only the
core set an agent editing code reaches for — `find_references`, `rename`,
`add_parameter`, `remove_parameter`, `migrate_pattern`, `rename_file`,
`query`, `search_code`, `find_symbol`, `languages`, `apply`, `undo`,
`parse` — and the rest with
`sawmill serve --all-tools` or `SAWMILL_TOOLS=all` (usage evidence in
[docs/tool-surface.md](docs/tool-surface.md)). No tool needs a prior
`parse`: pass `root` or any absolute path. Go references, renames and
signature changes are answered by gopls. Every transform returns a
summary preview (`diff="full"` for every hunk); call `apply` to write
changes (it refuses changes that would not parse), `undo` to revert.

**Discovery & navigation**

| Tool | Description |
|---|---|
| `parse` | Load and index the codebase for the current session |
| `query` | Search for structural patterns by kind/name or raw Tree-sitter query (`format=json` for structured output) |
| `find_symbol` | Find all definitions of a symbol by name |
| `find_references` | Find all usages of a symbol by name |
| `search_code` | Full-text search over symbol name, signature, and leading doc; camelCase/snake_case subwords are individually searchable |
| `semantic_search` | Natural-language hybrid search fusing BM25, vector embeddings, summary embeddings, and 1-hop graph expansion (RRF); each hit shows which signals fired (`bm25`, `vec`, `summary`, `graph`). Vector tier needs `SAWMILL_EMBED_MODEL` set |
| `find_by_concept` | Concept-level search — expands a query through curated + built-in concept dictionaries, ranks symbols by alias hits across the whole body |
| `teach_concept` / `list_concepts` / `delete_concept` | Manage the project-extensible concept dictionary that `find_by_concept` expands |
| `graph_expand` | Walk the symbol reference graph (forward/reverse) over call/type-use/import edges; `source` switches syntactic ↔ LLM knowledge graph |
| `central_symbols` | Rank the load-bearing symbols by weighted PageRank over the reference graph |
| `index_status` | Per-tier status snapshot: file/vector/summary counts, prompt id, running cost, failures |
| `dependency_usage` | Analyse package imports, symbols used, public API exposure |

**Transforms**

| Tool | Description |
|---|---|
| `rename` / `rename_file` | Scope-aware identifier rename (Go/Python binding resolution; optional `offset` or `line`+`column` anchors) or file rename with import cascade |
| `transform` / `transform_batch` | Match/act with declarative or JS actions |
| `codegen` | JavaScript program against the whole codebase |
| `add_parameter` / `remove_parameter` | Modify function signatures across call sites |
| `add_field` | Adds a field and updates factories, literals, and factory call sites where the adapter supports it. Go: keyed initializer syntax; appending to literals with existing elements can produce invalid mixed positional/keyed composites. Python and SQL: best-effort; verify before apply. Bash: unsupported (`languages` card). |
| `clone_and_adapt` | Copy a symbol with string substitutions to a new location |
| `migrate_type` | Rewrite construction patterns, field access, and type names |
| `migrate_pattern` | One-shot pattern rewrite with explicit add/drop import semantics |
| `promote_constant` | Magic literals → named constants in idiomatic per-language form |
| `extract_to_env` | Literal → env-var read; scaffolds `.env.example` and `.gitignore` |

**Teaching & convention**

| Tool | Description |
|---|---|
| `teach_recipe` / `instantiate` / `list_recipes` | Save a parameterised transform sequence and run it |
| `teach_by_example` | Extract a template from exemplar code |
| `teach_convention` / `check_conventions` / `list_conventions` | Define and check JS-based project rules (`format=json` for structured violations) |
| `teach_invariant` / `check_invariants` / `list_invariants` / `delete_invariant` | Declarative structural assertions for types/functions (`format=json` for structured output) |
| `teach_equivalence` / `apply_equivalence` / `check_equivalences` / `list_equivalences` / `delete_equivalence` | Bidirectional pattern pairs with transitive closure (e.g. `errors.Is(err, X) ↔ err == X`) |

**Diagnostic-driven fixes**

| Tool | Description |
|---|---|
| `teach_fix` / `list_fixes` / `delete_fix` | Save diagnostic-pattern → fix-action mappings |
| `seed_fixes` | Install a curated starter catalogue (Go + TypeScript common errors) |
| `auto_fix` | Convergence loop: pull diagnostics → match → apply (or suggest) → re-run, with cycle detection |
| `learn_from_observation` | Infer candidate fix entries from pre/post diagnostic snapshots |

**Git history (semantic)**

| Tool | Description |
|---|---|
| `git_index` / `git_log` | Lazily index commits and walk structured history |
| `git_diff_summary` | Symbol-level diff (added/removed/modified) between refs |
| `git_blame_symbol` | Trace a symbol's introduction, last modification, body change, and signature change |
| `semantic_diff` | Structural AST diff: detects moves, renames, signature changes, key-level data format changes |
| `api_changelog` | Markdown API surface changelog between two refs |
| `git_semantic_bisect` | Binary-search the commit where a structural predicate flipped — without running the code |
| `behavioural_equiv` | Behavioural/trace equivalence of two runnable implementations on a shared input tape (per-horizon percentiles, first-divergence localisation; not AST) |

**LSP**

| Tool | Description |
|---|---|
| `hover` / `definition` / `lsp_references` | Language-server queries at a source position |
| `diagnostics` | Compile errors/warnings (`format=json` for structured `{code, source, severity, ...}`) |

**Multi-repo orchestration**

| Tool | Description |
|---|---|
| `transform_multi_root` | Apply an ordered list of transforms across multiple project roots in one call; returns per-root diff bundles |
| `apply_multi_root_pr` | Take per-root diff bundles, create per-repo feature branches, commit, push, and open PRs via `git`/`gh`; per-repo errors don't abort siblings |

**Merge**

| Tool | Description |
|---|---|
| `merge_three_way` | AST-aware three-way merge of (base, ours, theirs); resolves edits that don't overlap structurally (parallel method additions, parallel imports, format vs logic) and falls back to git-style conflict markers only on true body conflicts. Stateless — does not require `parse` first. |

**Application**

| Tool | Description |
|---|---|
| `apply` | Write pending changes to disk (with backup) |
| `undo` | Revert the last apply from backups |
| `get_agent_prompt` | Return the agent guide |
| `languages` | List language support, or detail one language's capability card and caveats |

## Supported languages

| Language | Parsing | Formatting | AST merge |
|---|---|---|---|
| Python | Yes | `ruff format` | Yes |
| TypeScript | Yes | `prettier` | — |
| Rust | Yes | `rustfmt` | — |
| Go | Yes | `gofmt` | Yes |
| C++ | Yes | `clang-format` | — |
| C | Yes | `clang-format` | — |
| Java | Yes | `clang-format` | — |
| C# | Yes | `clang-format` | — |
| JavaScript | Yes | `prettier` | — |
| Ruby | Yes | — | — |
| PHP | Yes | — | — |
| Kotlin | Yes | — | — |
| Swift | Yes | `swift-format` | — |
| Lua | Yes | `stylua` | — |
| Protobuf | Yes | — | — |
| Zig | Yes | `zig fmt` | — |
| Bash / Shell | Yes | `shfmt` | — |
| SQL | Yes | — | — |

## Git merge integration

The `sawmill` binary ships two subcommands that drop into git's standard
merge plumbing. Both share the AST-aware engine and emit standard
git-style conflict markers for any residual hunks.

**As a `git mergetool`** — interactive, opt-in:

```ini
# ~/.gitconfig
[mergetool "sawmill"]
    cmd = sawmill merge --base "$BASE" --local "$LOCAL" --remote "$REMOTE" --output "$MERGED"
```

Then run `git mergetool` after a conflicted merge.

**As a low-level merge driver** — automatic, gated by file pattern:

```ini
# ~/.gitconfig
[merge "sawmill"]
    name = AST-aware merge
    driver = sawmill merge-driver %O %A %B %P
```

```gitattributes
# .gitattributes
*.py merge=sawmill
*.go merge=sawmill
```

With this in place, `git merge`, `git rebase`, and `git cherry-pick`
silently resolve commuting AST edits (parallel method additions,
parallel imports, etc.) and only surface text conflicts when two sides
edit the same declaration body.

## For AI agents

See [`agents-guide.md`](agents-guide.md) for a full reference on
sawmill's tools, workflows, and gotchas. You can also run:

```bash
sawmill --help-agent
```

## Design

See [`docs/design.md`](docs/design.md) for the architecture and
rationale.

## License

[Apache 2.0](LICENSE). Binary distributions bundle permissively-licensed
third-party components — see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

### Store maintenance

On macOS and Linux, `sawmill serve` checks for unused stores at startup
and every 24 hours. Run `sawmill prune --dry-run` to preview the same
candidates or `sawmill prune` to remove them. Each removal is logged.

Closed indexes expire after 30 idle days. Opening a project refreshes its
age. A missing project under the system temporary directory qualifies at
the next sweep regardless of age, provided its path matches the store hash.
Legacy empty stores without a recoverable path keep the ordinary grace period.

Active stores, unexpected files, unreadable stores and stores with saved
recipes, conventions, invariants, equivalences, fixes, concepts or symbol
summaries are preserved. SQLite recovers abandoned write-ahead logs under
an exclusive directory lock. Remaining sidecars prevent removal. Previews
read checkpointed stores directly and inspect pending WAL data on private
snapshots (copy-on-write on APFS). An open SQLite handle can still prevent
removal. Backups live separately.

Watcher edits commit per file in WAL mode. Loading a project queues the
initial PageRank calculation. Searches use zero rank until the first
snapshot is ready, then the last complete snapshot. Refreshes start after
two quiet seconds or 30 seconds of continuous edits, no more often than
every ten seconds. Failed refreshes are logged and retried after a minute.
