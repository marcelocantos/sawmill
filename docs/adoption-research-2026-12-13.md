# Why agents don't use Sawmill: 2026-12-13 measurements

The owner asked why agents underuse Sawmill. A Jevons Overseer worker
(Claude Opus 5.5) measured transcript usage and ran the same tasks both
ways on a scratch copy of a real repo.

## Verdict

Agents that tried Sawmill got wrong answers from it, so they went back
to `rg`. The tool is easy enough to find. On the owner's main
language (Go), the core verbs are incorrect: in the experiment they got
0 of 6 tasks right, while plain tools got 6 of 6. Until that changes,
pushing adoption harder (rules, hooks, more exposure) only spreads the
wrong answers.

## Usage, 2026-10-14 to 2026-12-13

| Client | Sawmill calls | Comparison |
|---|---|---|
| Claude Code (`~/.claude`) | 5 (3 denied by permissions, 2 `languages`) | ~93k Bash rg/grep calls, ~4.6k `sed -i`/`perl -pi`, 3.6k Edit |
| Claude in T3 Code (`~/.claude_canticode`) | 0: Sawmill is not registered in that profile | ~8.3k Bash rg/grep calls |
| Codex | 70 across ~21 sessions | ~11.8k `exec` calls |

- Codex calls by tool: parse 37, find_references 11, languages 6,
  add_field 5, find_symbol 4, migrate_pattern 2, apply 2, search_code 1,
  add_parameter 1, remove_parameter 1. The other 58 tools had no calls
  at all.
- 13 of the 37 Codex `parse` calls failed. Twelve were
  `parse(path=<file>)` → `scopes.yaml: not a directory`, and one was a
  300 s timeout on the yourworld2 root.
- 6 of 11 `find_references` calls returned "No call sites found" for
  symbols that have call sites (method calls, package-qualified calls,
  constants). Afterwards the agent went straight to `rg`.
- Claude's `~/.claude/settings.json` allowlists bullseye, mnemo and
  vellum, but not Sawmill, so background subagents are auto-denied.

## Experiment: mnemo at 6e059c2, 557 Go files, private daemon

The oracle for every task: `go build ./... && go vet ./...`, plus
`gopls references` for counts and a scope check for renames.

| Task | Sawmill | Plain tools |
|---|---|---|
| Find callers of `backup.DefaultDir` (13) | ✗ 1 found, printed twice | ✓ `rg -w`, 1 call, ~470 tok |
| Rename it to `DirBeside` | ✗ unanchored: also renamed `endpoint.DefaultDir`. Anchored: renamed the declaration only, so the build broke | ✓ rg+perl in 3 calls, or `gopls rename` in 1 |
| Add `dryRun bool` to `GCOldest` (12 callers) | ✗ wrote `dryRun: bool = false` (Python) and no callers | ✓ perl, 3 calls |
| Find callers of method `DBPath` (15) | ✗ 0 found | ✓ `rg`, 1 call |
| `os.IsNotExist` → `errors.Is(…, fs.ErrNotExist)` (65 sites, 35 files) | ✗ `add_import` put `import` above `package` in every file. ✓ without `add_import` plus `goimports`, at 38 KB of output | ✓ perl+goimports, 70 bytes of output |
| Audit exported funcs without doc comments (46) | ~ 40 of 46 after reading the 29 KB agent guide | ✓ one awk command |
| LSP `hover` / `lsp_references` | ✗ `file:////…` URI (T85) | — |

Cold parse: 26 s the first time and 6 s for a second clone. Each
clone gets its own ~255 MB store, and `~/.sawmill/stores` holds 10,684
store directories.

## Diagnosis

1. **Correctness:** the core reference and rename semantics ignore
   package qualifiers and selectors, and several write paths emit
   syntax for the wrong language or the wrong place. Each of these is
   a decisive defect on its own.
2. **Token cost runs the wrong way:** transforms echo full diffs back.
   An agent that edits by shell sees almost nothing and lets the
   compiler verify. "Saves tokens" does not hold today.
3. **Protocol friction:** the session must call `parse` first, stores
   are per path (so every worktree starts cold), and a query made right
   after an external edit answers stale for up to about 2 s.
4. **Surface:** 68 tools and ~57 KB of schemas, under generic names.
5. **Where Sawmill could win:** multi-line or nested structural
   pattern rewrites across languages that have no language-server
   rename, and only once they are correct. For Go, Rust and TS,
   `gopls`/rust-analyzer/tsserver already give precise
   rename and references in one call.

Targets: 🎯T117 (T117.1–T117.6), 🎯T118, 🎯T119, 🎯T120, 🎯T121; and
evidence added to 🎯T85.
