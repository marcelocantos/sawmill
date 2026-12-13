# Ledger and docs audit — 2026-12-02

Read-only. No build, test, or daemon. Evidence is from the tree on
`filler/audit-ledger-docs-2026-12-02` at the committed `master` tip this
branch was cut from. Every finding is marked **by reading**. A separate
run is auditing tests; this report does not.

Kinds: Bullseye ledger against the code, then documentation drift.
`bullseye.yaml` was not edited.

## Counts

82 targets in [bullseye.yaml](../../bullseye.yaml): 79 `achieved`, 1 `converging` (T65), 2 `set_aside` (T7, T26). None are `open`.

| Verdict | Count | Targets |
|---|---|---|
| Achieved, acceptance unmet | 6 | T4, T8, T33, T39, T39.2, T64 |
| Achieved, one clause unmet, name still true | 5 | T2, T10, T11, T40, T42 |
| Achieved, acceptance text ill-formed, state holds | 2 | T15, T16 |
| Achieved, declared residue already in the ledger | 1 | T57 |
| Live (converging, still wanted) | 1 | T65 |
| Set aside, and the code still does not meet it | 2 | T7, T26 |
| No contrary evidence in the paths read | 65 | the rest |

Zero non-achieved targets are already met by the code. T65 is the only
live one, and its CI bullet is still open.

## Targets

### T4 — working-tree CSTs are not a SQLite node table

Status `achieved` (2026-04-10). Acceptance says the nodes table holds
every parsed file, structural queries run as SQL, in-memory CSTs exist
only during a single file's parse, and cold start does not reparse.

By reading, the working-tree store is symbols, FTS, refs, and source
blobs ([go/store/store.go](../../go/store/store.go) schema around the
`files` / `symbols` tables). Queries parse on demand through a bounded
LRU ([go/forest/tree_cache.go](../../go/forest/tree_cache.go) line 17,
`DefaultCacheSize = 100`; [go/model/model.go](../../go/model/model.go)
lines 4–8 and 327–349, `FileAccessors` loads source and parses via the
cache). `ForestSnapshot` builds a transient forest for codegen
([go/model/model.go](../../go/model/model.go) lines 352–356). The
relational `nodes` table exists only for git blobs
([go/gitindex/store.go](../../go/gitindex/store.go) lines 87–128).

The memory-pressure motive is partly met by the LRU, not by the
acceptance text. Proposed action: rewrite T4 to the design that shipped
(source in SQLite, trees in an LRU, git history in `gitindex.nodes`),
or reopen it if SQL-backed working-tree queries are still wanted.

Check that would prove the current design, unrun: a query tool's call
path does not issue `SELECT` against `nodes` in the project `store.db`.

### T8 — four named transforms were never tools

Status `achieved` (2026-04-25). Acceptance lists `extract_to_config`,
`extract_to_env`, `extract_dsl`, `promote_constant`,
`align_representations`, `internalise_dependency`, `migrate_pattern`.

By reading, `Definitions()` registers only `promote_constant`,
`extract_to_env`, and `migrate_pattern` ([go/mcp/server.go](../../go/mcp/server.go)
lines 1116–1177). Those three match T8.1–T8.3. Nothing in the tool
switch ([go/mcp/server.go](../../go/mcp/server.go) lines 112–247) is
named `extract_to_config`, `extract_dsl`, `align_representations`, or
`internalise_dependency`. Proposed action: drop those four bullets from
T8, or reopen T8 for the missing transforms. Do not leave the parent
`achieved` while the bullets are the acceptance.

### T33 — the formula does not set PATH or declare tool deps

Status `achieved` (2026-04-27). Acceptance requires the formula
`service` block to set `environment_variables PATH:` to the Homebrew,
Cargo, local, and Go bin directories, and `depends_on` for `gh`,
`llvm`, `prettier`, `ruff` (and `mermaid-cli` if used).

By reading, [tapper/formula_includes.rb](../../tapper/formula_includes.rb)
is only:

```ruby
service do
  run [opt_bin/"sawmill", "serve"]
  keep_alive true
  log_path var/"log/sawmill/sawmill.log"
  error_log_path var/"log/sawmill/sawmill.log"
end
```

[tapper/install.rb](../../tapper/install.rb) is `bin.install` only. No
`depends_on` anywhere under `tapper/`. The dev-host LaunchAgent plist
does set that PATH ([launchd/com.marcelocantos.sawmill.plist](../../launchd/com.marcelocantos.sawmill.plist)
lines 14–21). `brew services` users do not get it from this tree.

[docs/audit-log.md](../audit-log.md) describes a v0.12.0 formula that
had those `depends_on` lines. The tracked tapper inputs no longer do.
Whether the published tap still has the old formula was not checked
(no network). Unrun: `gh api repos/marcelocantos/homebrew-tap/contents/Formula/sawmill.rb`.

Proposed action: reopen T33 against `tapper/formula_includes.rb`, or
record that the dev-host plist replaced the formula service block and
narrow the acceptance to that plist.

### T39 / T39.2 — vectors are BLOBs, not sqlite-vec

Status `achieved` (2026-06-29). T39 and T39.2 require a `symbols_vec`
virtual table via sqlite-vec, cosine top-K in SQL, and chunk text of
signature + leading doc + first N body lines.

By reading, [go/go.mod](../../go/go.mod) has no sqlite-vec module.
[go/store/store.go](../../go/store/store.go) lines 277–283 create a
normal table `symbol_vecs` with a `vec BLOB`. Cosine runs in Go over
maps loaded into the process ([go/embed/embedder.go](../../go/embed/embedder.go)
lines 36–51; [go/model/model.go](../../go/model/model.go) lines 64–70).
[go/store/vectors.go](../../go/store/vectors.go) lines 68–74 builds
embed text from name, signature, and doc, not body lines.
[go/model/embed.go](../../go/model/embed.go) (env `SAWMILL_EMBED_MODEL`)
talks to Ollama; [go/embed/embedder.go](../../go/embed/embedder.go)
lines 4–8 say inference is an external server.

T39.1 allows an HTTP sidecar "if the choice is documented in
design.md". [docs/design.md](../design.md) does not mention Ollama.
[docs/discovery-evals.yaml](../discovery-evals.yaml) does. The
`vec_freshness` table in T39.1's acceptance is columns on `symbol_vecs`
(`body_hash`, `model_id`), not its own table.

T39.3's fusion shape does exist: [go/model/retrieve.go](../../go/model/retrieve.go)
lines 122–137 append `bm25`, `vec`, `summary`, and `graph`. The
`semantic_search` tool description omits `summary`
([go/mcp/server.go](../../go/mcp/server.go) lines 450–451).

Proposed action: rewrite T39 and T39.2 to "float32 BLOBs in
`symbol_vecs`, cosine in process, Ollama when `SAWMILL_EMBED_MODEL` is
set". Performance bullets (60s cold index, 50ms top-K, 100
symbols/sec) were not timed.

### T64 — Supervisor is no longer the port owner

Status `achieved` (2026-09-23). Acceptance requires a tracked
Supervisor program that starts the Homebrew binary on `127.0.0.1:8765`
and stops `brew services`. The attestation names
`supervisor/install.sh` and `supervisorctl`.

By reading, there is no `supervisor/` directory. [launchd/install.sh](../../launchd/install.sh)
lines 33–48 stops a leftover supervisord program and boots out
`sh.brew.sawmill` / `homebrew.mxcl.sawmill`, then bootstraps
`com.marcelocantos.sawmill`. [CLAUDE.md](../../CLAUDE.md) lines 77–82
and [README.md](../../README.md) lines 85–91 describe that LaunchAgent.
The ledger still says the achieved state is Supervisor.

Proposed action: retire T64 as superseded by the LaunchAgent. File a
new target for "the dev host's port 8765 is owned by
`com.marcelocantos.sawmill`, and `brew services` is not also running".
That behaviour has no target today.

### T2 — handlers touch the store directly

Status `achieved`. A manager goroutine does own watcher events
([go/model/model.go](../../go/model/model.go) lines 40–43, 218). The
acceptance also says MCP handlers have no direct access to the forest
or the store. Handlers call `m.Store` and `FileAccessors`
([go/mcp/tools.go](../../go/mcp/tools.go) lines 133–137;
[go/model/model.go](../../go/model/model.go) lines 327–329). `Store` is
an exported field. Concurrent applies are serialised by `applyMu`
(lines 72–78), which is a lock, not the channel actor the acceptance
describes.

Proposed action: rewrite the "no direct access" bullet to "watcher
updates are single-threaded; applies take `applyMu`".

### T10 — git nodes are stored; two clauses are not

The `nodes`, `node_types`, `field_names`, and `commit_files` tables
match the acceptance ([go/gitindex/store.go](../../go/gitindex/store.go)
lines 87–128). Byte offsets are absolute `start_byte` / `end_byte`
(line 108), not delta-encoded. `blobs` stores `sha` and `language`
only (lines 97–100), not file bytes. Dedup of the parse is real;
"file content is stored once" is not, in this database. Content stays
in git objects ([go/gitrepo/gitrepo.go](../../go/gitrepo/gitrepo.go)
`FilesAtCommit`). Proposed action: delete the delta-encoding bullet
and say blob bytes are read from git, not copied into SQLite.

### T11 — first-parent only, no fan-out

HEAD is indexed at startup ([go/model/model.go](../../go/model/model.go)
lines 203–211). `git_index` calls `IndexAll` with a progress callback
([go/mcp/tools.go](../../go/mcp/tools.go) lines 4329–4357). Walks are
first-parent only ([go/gitrepo/gitrepo.go](../../go/gitrepo/gitrepo.go)
lines 112–135): "second-parent ancestors are not walked." Nothing else
reads `ParentHashes` beyond the first. The acceptance's "merge commits
fan out on demand" is unmet. Proposed action: drop that bullet, or
reopen it.

### T40 — opt-in is an environment variable

Summaries, `kg_edges`, cost fields, and `why=summary` exist
([go/store/store.go](../../go/store/store.go) lines 287–336;
[go/model/retrieve.go](../../go/model/retrieve.go) line 133). The
acceptance says opt-in is a flag in `bullseye.yaml` or on
`sawmill serve`. The code enables the summariser only when
`SAWMILL_SUMMARISE=1` ([go/model/summary.go](../../go/model/summary.go)
lines 26–31), process-wide, not per project. `sawmill serve`'s flag
set is `--addr` and `--debug-addr` ([go/cmd/sawmill/main.go](../../go/cmd/sawmill/main.go)
lines 67–71). Proposed action: name the env vars as the contract.

### T42 — in-root overwrite is refused, not backed up

The name holds: a `to` that escapes the root is rejected
([go/mcp/tools.go](../../go/mcp/tools.go) lines 2137–2145). The
acceptance also says an in-root overwrite takes a backup. The code
refuses any existing destination (lines 2146–2149) and the comment
says the rename is a bare `os.Rename` with no backup. Safer than the
bullet, not the same. Proposed action: change the bullet to "in-root
overwrite is refused".

### T15 and T16 — acceptance names targets that do not exist

Both are `achieved` and historically true (Go daemon, early milestones
done). T16's acceptance says "7 sub-targets (T11.1–T11.7)". Those ids
are not in the file. T11 is now git indexing. T15 says "originally
T1–T10" from the Rust era. Untestable as written. Proposed action:
replace both acceptances with one sentence of current fact, or leave
them as archive text and stop treating the id list as a check.

### T57 — residue is already disclosed

The context says the "tests still fail if the watchdog is removed"
clause is not satisfiable on gotreesitter v0.47.1 and is not claimed.
[go/go.mod](../../go/go.mod) line 11 requires
`github.com/odvcencio/gotreesitter v0.47.1` with no `replace`. No new
verdict. Do not re-open it on that clause.

### T65 — live, and one bullet is backwards

Status `converging`. [Makefile](../../Makefile) lines 10–12 builds
`bin/sawmill` and runs `scripts/sign.sh com.marcelocantos.sawmill`.
[scripts/sign.sh](../../scripts/sign.sh) lines 15–37 signs with
`Developer ID Application: Canticode Pty Ltd (N29CRQ669R)`, checks
`Identifier=` and `TeamIdentifier=N29CRQ669R`, and on failure prints
`could not sign` and exits 0. That matches the local bullets. Unrun:
`codesign --display --verbose=2 bin/sawmill` after `make build`.

[.github/workflows/release.yml](../../.github/workflows/release.yml)
builds a tarball and uploads it. It does not call `sign.sh`. The
acceptance bullet "Open: CI-built release tarballs are not signed" is
ill-formed: satisfying it means staying unsigned, which contradicts
the target name.

Proposed rewrite of that bullet: "Release tarballs are signed with
identifier `com.marcelocantos.sawmill` and team `N29CRQ669R`, or the
formula documents that the Homebrew binary stays ad hoc." Next step
is an owner decision about a certificate in CI. Files:
`release.yml`, `scripts/sign.sh`. Does not wait on code elsewhere.

### T7 and T26 — still correctly set aside

[go/injection/grammars_test.go](../../go/injection/grammars_test.go)
parses standalone SQL, regex, and GraphQL grammars. It does not parse
a host-language string literal, and no MCP tool returns embedded-grammar
nodes. T26's set-aside reason still matches. T7 depends on T26 and has
no cross-file identity code. Leave both parked. Not duplicates.

### Achieved targets with no contrary evidence in the paths read

Tool names for T1, T1.1–T1.4, T3, T3.1–T3.5, T5, T6, T12–T14, T17–T23,
T24 (`format` on the check tools), T25, T27, T28, T29–T32, T34–T38.3,
T39.3 (fusion, aside from the sqlite-vec parent), T41, T43–T45, T48,
T50, T52–T56, T58, T59, T8.1–T8.3, and T9 are present where the
acceptance names a tool or a package. Spot checks:

- T28: `WithHeartbeatInterval(30*time.Second)` at [go/daemon/daemon.go](../../go/daemon/daemon.go) line 192.
- T41 and T43–T45: `Existed`, `Mode`, `ErrStaleContent`, and `rollbackRenames` in [go/forest/forest.go](../../go/forest/forest.go) lines 180–355.
- T48: `vecsMu` around `SummaryVecs` in [go/model/model.go](../../go/model/model.go) lines 62–70 and [go/model/retrieve.go](../../go/model/retrieve.go) lines 174–196.
- T56: `MaxParseDuration` and `ShouldParse` in [go/forest/parse_guard.go](../../go/forest/parse_guard.go).
- T59: [release.yml](../../.github/workflows/release.yml) has no `homebrew-releaser`. [Makefile](../../Makefile) lines 22–25 call [scripts/release-tap.sh](../../scripts/release-tap.sh). No workflow file contains `HOMEBREW_TAP_TOKEN`.
- T25 and T27: demos at [docs/demos/multi-repo-transform.md](../demos/multi-repo-transform.md) and [docs/demos/multi-repo-pr.md](../demos/multi-repo-pr.md).

Not re-proved line by line this pass: T3.2 cycle detection, T13 move
detection, T36 recall numbers, T46 bracket nesting, T47 partial-failure
backup retention, T49 apply-dir uniqueness (the comment in
[go/paths/paths.go](../../go/paths/paths.go) lines 61–77 describes it),
T51 particle oracle, T54 matrix, T58 descriptor fraction. No removed
symbol turned up for those names.

### Behaviour with no target

- The dev host's port owner is the LaunchAgent, not Supervisor. See T64.
- [launchd/run-sawmill.sh](../../launchd/run-sawmill.sh) lines 17–23 run
  a `daemon-pin` copy when that tool exists, otherwise the Homebrew
  binary. No target describes the pin.
- Diagnostics listen on `127.0.0.1:8766` unless `--debug-addr` is empty
  ([go/paths/paths.go](../../go/paths/paths.go) lines 37–41,
  [go/daemon/debug.go](../../go/daemon/debug.go)). No target. README and
  STABILITY do not mention it. `--help-agent` does
  ([go/cmd/sawmill/main.go](../../go/cmd/sawmill/main.go) lines 87–92).
- Conventions do not run on `apply`. See the docs section. No target
  states either contract ("block apply" or "only when
  `check_conventions` is called").
- STABILITY still lists "no `delete_recipe`" as a 1.0 gap
  ([STABILITY.md](../../STABILITY.md) lines 127–129). No target.

## Docs

Current-facing docs only. Dated logs ([docs/audit-log.md](../audit-log.md),
[docs/audit-2026-04-05.md](../audit-2026-04-05.md),
[go/docs/audit-log.md](../../go/docs/audit-log.md)) are history; they
are drift only where a reader is told they describe the tree now.

### Conventions are not checked on apply

| Claim | Where | Code | Proposed wording |
|---|---|---|---|
| Rules are "verified on every apply" | [README.md](../../README.md) lines 28–29 | `handleApply` writes files, renames, and reindexes. It never calls `RunConventionCheck` ([go/mcp/tools.go](../../go/mcp/tools.go) lines 1279–1341). Checks run only in `handleCheckConventions` (line 1556). | "Conventions are JavaScript checks you run with `check_conventions`. `apply` does not run them and does not block on them." |
| "Conventions are checked on apply. … Violations block the apply." | [agents-guide.md](../../agents-guide.md) lines 562–564, and the same lines in [go/mcp/agents-guide.md](../../go/mcp/agents-guide.md) | same | same wording |
| "convention checking on `apply`" as a completed frontier | [docs/frontier.md](../frontier.md) line 12 | same | Mark the file as a 2026-04 snapshot, or delete that clause. |
| "Convention check — does the result satisfy … before `apply`" | [docs/design.md](../design.md) lines 897–901 | same | "Convention checks are a separate tool." |

`get_agent_prompt` returns the embedded copy
([go/mcp/tools.go](../../go/mcp/tools.go) lines 37–42 and 1859–1862), so
the false sentence is what the server tells an agent. Release CI copies
the root guide over the embedded file before `go build`
([.github/workflows/release.yml](../../.github/workflows/release.yml)
lines 39–40). A local `go build` embeds the committed copy, which is
also missing the root guide's last paragraph on library files not being
watched (diff is only that paragraph, root lines 614–621).

### Design, frontier, and convergence report still describe another tree

[docs/design.md](../design.md) is titled version 0.5, April 2026, and
[README.md](../../README.md) line 327 and [CLAUDE.md](../../CLAUDE.md)
line 65 point at it as the architecture. It says the implementation
language is Rust (line 560), Tree-sitter via the Rust crate and
`.so` grammars (lines 116–120), `rayon` and `notify` (lines 568, 842),
a `LanguageAdapter` trait in Rust (lines 141–154), and an in-memory
forest of every file (lines 847–848). The code is Go, `gotreesitter`
([go/tscompat/tscompat.go](../../go/tscompat/tscompat.go) lines 4–6),
fsnotify, and an LRU of 100 trees.

[docs/frontier.md](../frontier.md) says frontiers D and E are next and
H (multi-workspace) and K (agent prompt) are deferred. Multi-root tools
and `get_agent_prompt` ship. `ctx.typeOf` exists
([go/codegen/codegen.go](../../go/codegen/codegen.go) lines 320–324).
The file is an April 2026 plan with no "superseded" banner.

[docs/convergence-report.md](../convergence-report.md) is dated
2026-04-07 and uses the old ids: its T17 is dependency impact (now
T21), its T12 is equivalences (now T1), and it says `dependency_usage`
is not registered. The tool is registered
([go/mcp/server.go](../../go/mcp/server.go) line 178). It also tells
the reader to open `docs/targets.md` (line 69), which is not in the
tree.

Proposed wording for all three: a one-line banner, "Snapshot of
April 2026. Current architecture is CLAUDE.md. Current targets are
bullseye.yaml." CLAUDE.md's layout block should drop `docs/targets.md`.

### CLAUDE.md and STABILITY.md counts

| Claim | Where | Code | Proposed wording |
|---|---|---|---|
| "MCP server (66 tools)" | [CLAUDE.md](../../CLAUDE.md) line 38 | 68 `NewTool` calls and 68 `case` arms in [go/mcp/server.go](../../go/mcp/server.go) | "68 tools" |
| `docs/targets.md` | [CLAUDE.md](../../CLAUDE.md) line 66 | file absent; targets are `bullseye.yaml` | "`bullseye.yaml` — convergence targets" |
| dependency `go-tree-sitter` | [CLAUDE.md](../../CLAUDE.md) line 110 | module is `github.com/odvcencio/gotreesitter` | "gotreesitter (via tscompat)" |
| "MCP tools (68 tools)" and a table of 59 tools | [STABILITY.md](../../STABILITY.md) line 26 and the table through line 88 | missing from the table, present in code: `search_code`, `semantic_search`, `find_by_concept`, `teach_concept`, `list_concepts`, `delete_concept`, `graph_expand`, `central_symbols`, `index_status` | Add the nine rows, or say the table is the pre-discovery surface. |
| "The watcher is new and lightly tested (4 tests)" | [STABILITY.md](../../STABILITY.md) lines 121–122 | 10 `Test` functions under `go/watcher/` | "10 watcher tests" (honesty of "lightly" is a judgement) |
| "across all five adapters" | [STABILITY.md](../../STABILITY.md) line 162 | README lists 19 languages | "across the language adapters" |
| CLI catalogue has no `--debug-addr` | [STABILITY.md](../../STABILITY.md) lines 14–24 | flag exists, default `127.0.0.1:8766` | Add the flag: default on, empty disables. |

README's tool list matches the 68 names. Its language table matches
T55's "list all five" for Lua, Protobuf, Zig, Bash, and SQL.

### Other current claims

- Agents guide, tips: "`path` scoping … Default is `.`"
  ([agents-guide.md](../../agents-guide.md) lines 554–556). Empty
  `path` means no filter. A non-empty value is a substring of the
  stored path ([go/model/model.go](../../go/model/model.go) lines
  337–339), not a directory walk. Proposed: "Omit `path` to search the
  whole parsed tree. A value is a substring of the file path."
- `semantic_search` help text lists `why` as `bm25`, `vec`, `graph`
  only ([go/mcp/server.go](../../go/mcp/server.go) lines 450–451).
  Retrieval also emits `summary`. Proposed: add `summary`.
- [docs/TODO.md](../TODO.md) is a finished Rust-era checklist, including
  setting `HOMEBREW_TAP_TOKEN` for a release workflow that no longer
  reads it. Proposed: delete the file. Not done here.
- Short `sawmill` usage ([go/cmd/sawmill/main.go](../../go/cmd/sawmill/main.go)
  lines 29–35) omits `--help-agent`, `--addr`, and `--debug-addr`.
  The long help includes them. Minor.

README's brew-services plus LaunchAgent install section matches
`launchd/install.sh`. Merge subcommands match `main.go`. Heartbeat is
not a doc claim that the code breaks.

## Coverage

Read through: `bullseye.yaml`, `README.md`, `CLAUDE.md`, `STABILITY.md`,
`Makefile`, `docs/frontier.md`, `docs/TODO.md`, `docs/convergence-report.md`
(through the gap list), `docs/design.md` sections 1–3 and 5–9 (section 4
middle and 9.2–9.3 sampled), `agents-guide.md` (start, tool-table
headings, tips), `go/mcp/agents-guide.md` via diff against the root,
`launchd/*`, `tapper/*`, `tapper.yaml`, `scripts/sign.sh`,
`scripts/hooks/pre-push`, both GitHub workflows, `go/cmd/sawmill/main.go`,
`go/paths/paths.go`, `go/injection/grammars_test.go`, and the cited
spans of `daemon.go`, `forest.go`, `model.go`, `retrieve.go`,
`summary.go`, `store.go`, `vectors.go`, `gitindex/store.go`,
`gitindex/indexer.go`, `gitrepo.go`, `server.go`, `tools.go`,
`codegen.go`, `embedder.go`, `tree_cache.go`, `parse_guard.go`.

Not read line by line: most of `go/mcp/tools.go` (5033 lines) outside
apply, rename_file, parse, conventions, and git index; adapter bodies;
merge engine bodies; test files (out of scope except where a target
names one); `docs/design.md` section 4 in full; `docs/papers/`,
`docs/agent-usage-archaeology.md`, and the two historical audit write-ups
beyond searches. Package comments were scanned. Nothing in those
comments contradicted a finding above. A line-by-line appendix of all
210 Go files was not produced. Tests were left to the other run.

Unrun checks, if someone wants runtime confirmation:

- `codesign --display --verbose=2 bin/sawmill` after a local `make build`
- `gh api repos/marcelocantos/homebrew-tap/contents/Formula/sawmill.rb`
- `rg -n 'extract_to_config|extract_dsl|align_representations|internalise' go`
- `rg -n 'sqlite-vec|symbols_vec' go`

## Intake

Checked by reading the cited files on this branch. The report was treated as unverified. Ledger writes went through bullseye in this worktree. `bullseye_query` view `validate` reports no errors (warnings only). Acceptance text on reopened targets was not narrowed to the code that shipped.

| Finding | Class | Change |
|---|---|---|
| T4 nodes table | confirmed | Reopened. Acceptance unchanged. |
| T8 four missing transforms | confirmed | Reopened. `depends_on` is now T8.1–T8.3 so the open umbrella is valid. Those three stay achieved. |
| T33 formula PATH and depends_on | confirmed | Reopened. Acceptance stays the formula, not the dev-host plist. |
| T39 sqlite-vec, chunk text, local model | confirmed | Reopened. `depends_on` is T38, T39.1, T39.2, T39.3. |
| T39.1 design.md record, body lines, `vec_freshness` | confirmed | Reopened. `depends_on` T39 removed; the reverse edge cycled once T39 listed its children. |
| T39.2 virtual table and SQL top-K | confirmed | Reopened. Acceptance unchanged. |
| T39.3 fusion | partly confirmed | The `bm25` / `vec` / `summary` / `graph` fusion is in `go/model/retrieve.go`. Reopened because validate rejects an achieved target that depends on open T39.2. Acceptance unchanged. |
| T64 Supervisor | confirmed | Reopened. Acceptance still says Supervisor. Do not reinstall supervisord. Successor contract is T69. |
| T2 channel actor | partly confirmed | A manager goroutine exists. Handlers still touch the store, and applies take `applyMu`. Reopened. The no-direct-access bullet stays. |
| T10 delta encoding and stored bytes | partly confirmed | The git node tables exist. Offsets are absolute. `blobs` has no file bytes. Reopened. |
| T11 merge fan-out | partly confirmed | HEAD indexing and `IndexAll` exist. Walks use the first parent only. Reopened. |
| T6 | confirmed as the parent of T10 and T11 | Reopened because it depends on them. Its own tool list was not the failure. |
| T12, T13, T14 | not unmet on their own bullets | Reopened because validate rejects achieved-on-open-dependency (T11, T10, T11). Acceptance unchanged. |
| T40 opt-in flag | partly confirmed | Summaries, `kg_edges`, and `why=summary` exist. Opt-in is `SAWMILL_SUMMARISE=1`. Reopened. `depends_on` is T39, T40.1, T40.2. |
| T40.1, T40.2 | not unmet on their own bullets | Reopened because they sit on open T40. T40.1 no longer `depends_on` T40 (that edge cycled). Acceptance unchanged. |
| T42 in-root backup | partly confirmed | Escapes are rejected and existing destinations are refused. No backup. Reopened. The backup bullet stays. |
| T15, T16 dead ids | confirmed | Wording replaced without dropping the historical claim. Re-achieved in this intake. Still achieved. |
| T57 watchdog residue | already covered | The residue is already in the target context. Not reopened. |
| T65 unsigned-tarball bullet | confirmed | The bullet was met by staying unsigned. It now requires a signed release tarball, or the formula documenting that the Homebrew binary stays ad hoc. Still converging. |
| T7, T26 | confirmed | Still set aside. Left there. |
| Achieved targets with no contrary evidence | partly confirmed | Spot checks held: T28 heartbeat, T48 `vecsMu`, T56 `MaxParseDuration`, T59 no `homebrew-releaser`, 68 `NewTool` calls and 68 `case` arms. The other names in that list were not re-proved. No status change. |
| LaunchAgent port owner | confirmed | Filed T69. Live `launchctl` / `lsof` check is the acceptance. Not achieved. |
| `daemon-pin` launcher | confirmed | Filed T68. The branch is already in `launchd/run-sawmill.sh`. Not achieved. |
| Diagnostics port 8766 | confirmed | Filed T66. STABILITY.md and README.md now name the flag. Not achieved. |
| Conventions have no target | confirmed | Code is a separate `check_conventions` tool. Docs corrected. No new target. |
| No `delete_recipe` | confirmed | Filed T70. The STABILITY.md gap line stays until the tool exists. |
| `semantic_search` omits `summary`; short usage omits flags | confirmed | Filed T67. Go sources were not edited. README.md's `semantic_search` row now names `summary`. |
| Conventions "on every apply" | confirmed | README.md, both agent guides, `docs/design.md` §9.6, and the frontier table cell now say `apply` does not run them. |
| design, frontier, convergence-report | confirmed | April 2026 snapshot banners. Frontier also notes that multi-root tools, `get_agent_prompt`, and `ctx.typeOf` have shipped. |
| CLAUDE.md counts and layout | confirmed | 68 tools, `bullseye.yaml`, gotreesitter via tscompat, LRU instead of a resident forest. |
| STABILITY.md catalogue | confirmed | Nine discovery rows, 10 watcher tests, "language adapters", `--debug-addr`. |
| `path` scoping | confirmed | Both agent guides: omit `path` for the whole tree; a value is a substring. |
| Embedded guide missing the library paragraph | confirmed | That paragraph is now in `go/mcp/agents-guide.md`. |
| `docs/TODO.md` | confirmed | Deleted. It was a finished checklist, and it told the reader to set `HOMEBREW_TAP_TOKEN`. |
| README tool list matches 68 names | partly confirmed | The heading says 68 and the discovery rows are present. Names were not diffed one by one against `server.go`. |

New ids: T66 diagnostics listener, T67 help text, T68 daemon-pin, T69 LaunchAgent port owner, T70 `delete_recipe`.
