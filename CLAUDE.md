# Sawmill

MCP server for AST-level multi-language code transformations. Built in Go
with Tree-sitter, QuickJS, and SQLite (all pure Go, no CGo).

## Build & test

```bash
cd go
go build ./...                    # Build all packages
go build ./cmd/sawmill            # Build the CLI binary
go test ./... -count=1 -race      # Run all tests — always -race: CI uses it,
                                  # and omitting it hides races locally
make build                        # Build binary to bin/sawmill (from repo root)
make test                         # Run all tests (from repo root, CI-identical)
```

Run `make gate` before pushing. It runs `make test` in a fresh checkout
and records the tested tree in the local Git directory. The pre-push hook
checks the attestation for each pushed tree, then runs Go build and vet.
Enable it with `git config core.hooksPath scripts/hooks`.

Requires Go 1.26+.

Every macOS binary built here is signed with Canticode's Developer ID under the
fixed identifier `com.marcelocantos.sawmill` (`scripts/sign.sh`, called by
`make build`), so macOS privacy grants survive a rebuild instead of being
re-asked for each new ad hoc hash. Use the same identifier for any other
local build or install path. A `signed ...` line means success; `could not
sign` means the binary stayed ad hoc (missing identity; the build still
succeeds). Release tarballs are built in CI (`.github/workflows/release.yml`),
which has no certificate, so the Homebrew binary stays ad hoc until that
changes.

## Project layout

```
go/
  cmd/sawmill/main.go — CLI entry point (serve, version)
  mcp/              — MCP server (68 tools; 13 core registered by default, surface.go)
    server.go       — Per-session Handler + tool registration with mcp-go
    tools.go        — All tool handler implementations
    helpers.go      — Batch transform helpers, parameter editing
  model/model.go    — CodebaseModel (persistent state, incremental parsing)
  modelpool/        — Ref-counted shared CodebaseModel pool keyed by project root
  daemon/daemon.go  — HTTP MCP server (mcp-go streamable HTTP transport)
  forest/forest.go  — Forest/ParsedFile, apply_with_backup, undo
  store/store.go    — SQLite store (files, symbols, recipes, conventions)
  adapters/         — Language adapters (Python, Rust, TS, JS, Go, C, C++, Java, C#, Ruby, PHP, Kotlin, Swift, Lua, Protobuf, Zig, Bash, SQL)
  transform/        — Match/act engine
  rewrite/          — Range-based source rewriting, AST rename, diff
  codegen/          — JavaScript code generation runtime (ctx API)
  jsengine/         — QuickJS-based per-node JS transforms
  exemplar/         — Teach-by-example template extraction
  semdiff/          — Structural AST diffing (moves, renames, signatures, data formats)
  bisect/           — Semantic git bisect (binary search on structural predicates)
  index/            — Symbol extraction from Tree-sitter trees
  watcher/          — File system watcher with debouncing
tapper/
  install.rb        — formula install stanza (tapper input)
  formula_includes.rb — formula service block (tapper input)
launchd/
  com.marcelocantos.sawmill.plist — LaunchAgent template for the dev host
  run-sawmill.sh   — Homebrew binary launcher for the shared MCP port
  install.sh       — render, stop brew services, load the LaunchAgent
docs/
  design.md         — April 2026 design snapshot (current architecture is CLAUDE.md)
bullseye.yaml       — Convergence targets
agents-guide.md     — Reference for AI coding agents (embedded in binary)
```

## Architecture

Sawmill runs as a single global HTTP MCP server (`sawmill serve`) listening
on `127.0.0.1:8765` by default. Stdio-based MCP clients (Claude Code, etc.)
connect through a transparent gateway such as mcpbridge, which translates
stdio ↔ streamable HTTP without altering the protocol.

On this development host, `launchd/install.sh` transfers the shared port
from `brew services` to the hand-written LaunchAgent
`com.marcelocantos.sawmill`, which launches the installed Homebrew binary.
Restart it with `launchctl kickstart -k gui/$(id -u)/com.marcelocantos.sawmill`
(or `svc restart sawmill` where the `svc` helper is installed). Keep tree
builds on another address.

A session binds to a project root on its first call: from a `root`
argument, an absolute path argument, the client's MCP roots, or an
explicit `parse` (mcp/bind.go). Every call first refreshes files whose
mtime moved (model.Refresh), so answers never trail an outside edit.
Go references, rename and add_parameter are answered by gopls through
lspclient (mcp/gosem.go); apply refuses changes that add syntax errors
(mcp/apply_gate.go). The server lazily loads and shares a `CodebaseModel` per
unique project root via `modelpool.Pool` — multiple sessions targeting
the same root amortise parsing cost.

Each session gets its own per-session state (pending changes, backups)
while sharing the underlying model.

Each model ties together:
- Source and symbols in SQLite, with trees parsed on demand through a
  bounded LRU (100). A transient forest is built only for codegen and
  similar tools
- A `Store` (SQLite: file metadata, symbol index, recipes, conventions)
- A `Watcher` for live incremental updates (kqueue or fsnotify, with debouncing),
  confined to the project root and to owned scope: symlinks are not
  followed out of the tree, and library dirs are indexed but not watched
  (one descriptor per watched file on macOS)
- The daemon lowers its descriptor limit to `fdusage.Cap` and leaves a
  reserve for sockets and indexing. Kqueue enrollment checks a shared
  budget at startup and on growth, and releases old subtrees on moves.
  Incomplete coverage falls back to refreshing on every query. The
  daemon reports coverage loss, high usage and measurement failures as
  keyed Jevons notices and reconciles those notices on startup.

All transforms produce diff previews. Changes are only written on explicit
`apply` (with backup files for `undo`).

## Key conventions

- All MCP tools are registered in `mcp/server.go` via mcp-go's AddTool
- Language adapters implement the `LanguageAdapter` interface in `adapters/`
- JavaScript code generation receives a `ctx` object with `fields()`,
  `methods()`, `addField()`, `addMethod()`, `addImport()`, etc.
- Pure Go dependencies throughout: modernc.org/quickjs, modernc.org/sqlite,
  fsnotify, gotreesitter (via tscompat)

## Delivery

Merged to master.

## Gates

profile: base
