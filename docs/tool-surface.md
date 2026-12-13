# Default tool surface (🎯T120)

Sawmill registers 13 tools by default and all 68 with
`sawmill serve --all-tools` (or `SAWMILL_TOOLS=all`). The list lives in
`go/mcp/surface.go` (`CoreTools`).

## Why

Measured 2026-10-14 to 2026-12-13 (see
[adoption-research-2026-12-13.md](adoption-research-2026-12-13.md)):

| Tool | Calls (Codex, the only regular client) |
|---|---|
| parse | 37 |
| find_references | 11 |
| languages | 6 |
| add_field | 5 |
| find_symbol | 4 |
| migrate_pattern | 2 |
| apply | 2 |
| search_code | 1 |
| add_parameter | 1 |
| remove_parameter | 1 |
| the other 58 tools | 0 |

Claude Code made 5 calls in the same window (3 permission denials, 2
`languages`); Claude in T3 Code made none. Every LSP, git-history,
recipe, convention, invariant, equivalence, fix, concept, merge and bisect
tool went uncalled. Their schemas were about 57 KB that every session
carried.

## The core set

| Tool | Why it is in |
|---|---|
| find_references | Second most called; the reason agents try sawmill |
| rename | The verb rg+sed does worst |
| add_parameter, remove_parameter | Signature changes; called, and the T117 tasks |
| migrate_pattern | Structural rewrite with import management |
| rename_file | Moves with import updates; no plain-tool equivalent |
| query | Structural search, and the doc-comment audit (`exported`, `undocumented`) |
| search_code | Discovery by partial name or doc text |
| find_symbol | Discovery by exact name; called, and asked for in review |
| languages | Capability cards; an agent needs them before trusting a verb in a weaker language |
| apply, undo | Needed by every transform |
| parse | Kept for clients that still call it first; never required |

`add_field` had calls but stays out: it writes malformed code in Python
and SQL (🎯T122), which apply's parse gate now refuses. `languages` and
`find_symbol` were first left out and restored after review: without
them an agent loses its capability check and exact-name lookup.

Each core tool's description opens with when to choose it over rg, sed or
an edit, and says what it cannot do (`coreDescriptions` in surface.go).
