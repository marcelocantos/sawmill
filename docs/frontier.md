# Sawmill Frontier Roadmap

> Snapshot of April 2026. Current architecture is CLAUDE.md. Current targets are bullseye.yaml. Multi-root tools and `get_agent_prompt` have since shipped, and `ctx.typeOf` exists.

**Date:** April 2026
**Status:** Frontiers A, B, C, and E complete. D is next.

## Completed

| Item | What was built |
|---|---|
| **A. Rich ctx API** | `.fields()`, `.methods()`, `.addField()`, `.addMethod()`, `ctx.addImport()`, doc comment support |
| **B. Teach by example** | `teach_by_example` tool with case-aware template extraction and multi-file patterns |
| **C. Convention invariants** | `teach_convention` and `check_conventions`. `apply` does not run them |
| **E. LSP on `ctx`** | `ctx.typeOf`, `ctx.definition`, `ctx.lspReferences`, `ctx.diagnostics` when `ctx.hasLsp`; `ctx.implementors` still absent |

## Active Frontier

### D. Structural Pre-flight Checks

Beyond "does it parse?" — detect problems before writing to disk:

- **Dangling references**: renamed a symbol but a call site still
  uses the old name. Cross-reference the symbol index before and
  after the edit.
- **Missing imports**: moved a symbol to another file but didn't
  add an import at the use sites.
- **Orphaned code**: deleted a function but its tests still exist.

Uses the symbol index and Tree-sitter queries, not LSP. Fast and
available even when no LSP server is running.

## Deferred (Future Work)

These are valuable but not needed for the near-term use case.

- **F. Incremental Tree-sitter re-parse** — performance for large
  files via `tree.edit()` + incremental parse. Current whole-file
  re-parse is fast enough.
- **G. Change decomposition** — sharding large changes by package
  boundary with per-shard validation. Matters for large-scale
  migrations, not daily work.
- **H. Multi-workspace support** — tracking multiple project roots
  for monorepos or cross-repo operations.
- **I. Automatic LSP management** — detect/install missing LSP
  servers automatically.
- **J. Plugin system** — user-defined language adapters, recipe
  marketplace, convention packs.
- **K. Agent prompt generation** — server generates a rich system
  prompt describing its capabilities, recipes, and conventions.
  **Initial cut implemented**: MCP instructions serve the full
  agents-guide; `get_agent_prompt` tool returns the guide plus
  dynamic project-specific recipes and conventions.
- **L. WASM build** — browser playground. Needs a user community
  first.

## Design Principles

1. **The agent decides what; the platform decides how.**
2. **Degrade, don't fail.** LSP unavailable? Structural queries
   still work.
3. **Teach once, use forever.** Recipes, conventions, and patterns
   accumulate value across sessions.
4. **Diff is the universal interface.** Every operation produces a
   previewable diff.
5. **Code is the language.** No custom DSLs. Input and output are
   code.
