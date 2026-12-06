# State machines — pass record

Date: 2026-12-06. Lens: state-machines, version 1.
Product kind: daemon (HTTP MCP server, per-session handlers, shared per-root models). Applies: yes.
Mode: analysis. No product code changed. Targets below are filed; see Filed.

Every number is **by reading**. This dispatch forbade builds, tests, servers, and the running daemon, so there is no run-to-run spread. The lens's own measurement section is structural (source plus git history plus which transitions the tests name). Wiring the ratchet still belongs in `make test` ([Makefile](Makefile) line 16, `cd go && go test ./... -count=1 -race`).

## Baseline

Eight lifecycles. Seven are product logic. The LSP client is a wire protocol and is reported only.

| Lifecycle | Where state lives | State-bearing fields | Mutation sites | Representable | Legal | Bug-fix commits (by reading `git log`) | Transition coverage (tests named, not run) |
|---|---|---|---|---|---|---|---|
| MCP session | [go/daemon/daemon.go](go/daemon/daemon.go) `sessionEntry`; [go/mcp/server.go](go/mcp/server.go) `Handler` | registry: `handler`, `lastUsed`. handler: `model`, `release`, `pending`, `lastBackups` (4 pointers) | registry: 4 (`get` 83, `remove` 96, `reapIdle` 111, `closeAll` 139). `pending`: 17 (listed below). `lastBackups`: 4 ([go/mcp/tools.go](go/mcp/tools.go) 118, 1301, 1311, 1359) | 2^4 = 16 pointer shapes, plus a closed handler the registry has already dropped | 5 live shapes | `62fced0` (idle reap; comment at daemon.go 45–51 records twenty bridges pinning models) | 4 registry tests in [go/daemon/session_test.go](go/daemon/session_test.go). Apply/undo happy path and partial rename in [go/mcp/tools_test.go](go/mcp/tools_test.go), [go/mcp/apply_partial_undo_test.go](go/mcp/apply_partial_undo_test.go). Rebind-clears-pending, `remove`, `closeAll`: no test |
| Model pool | [go/modelpool/modelpool.go](go/modelpool/modelpool.go) `entry` | `refs int`, `timer *Timer`, `model` | 4: `Get` 40, `Release` 64, timer func 74, `CloseAll` 87 | unbounded (`refs` is an unconstrained int) | 2: borrowed (`refs >= 1`, timer nil); idle (`refs == 0`, one timer) | pool introduced in `b37f6dc`; no later fix commit (`git log -- go/modelpool/modelpool.go`) | 0 tests under `go/modelpool/`. One indirect release count in `TestReapingReleasesTheBorrowedModel` |
| Model manager and working-tree index | [go/model/model.go](go/model/model.go) `CodebaseModel` | `done`, `stopped`, `events`, `reindex`, `w`, `forest` (ephemeral). Two goroutines have no field: `IndexHead` (207), summariser ([go/model/summary.go](go/model/summary.go) 54) | `runManager` 551 is the single loop for watcher events and `ReindexNow`. `Close` 307 closes `done` once, then LSP, cache, watcher, git store, sqlite store | running / stopping / stopped, plus "background work still running after `stopped`" which has no field | manager loop is one owner. The two extra goroutines are outside it | index/watcher/parse family, 7 commits: `30f0652`, `7b34e6b`, `ff41b6d`, `8f7030e`, `fcbbf19`, `04e5849`, `62fced0` | `TestAtomicReplaceKeepsFileIndexed`, `TestRealRemovalStillDeindexes` ([go/model/apply_removal_test.go](go/model/apply_removal_test.go)). `Close` during `IndexHead` or summariser: no test. Second `Close`: no test |
| Watcher debounce | [go/watcher/watcher.go](go/watcher/watcher.go) `pending` map inside `run` | per path: `kind` (3 values) + `deadline`. `closed sync.Once` | kind written at 222 (first event) and kept at 220 (later events in the window) | 3 kinds, and any sequence in one 100 ms window | a single flushed event whose kind matches what the manager must do | same family as the manager row; debounce rule dates from `30f0652` (`git log -S 'Preserve the original kind'`) | lone Created, Modified, Removed, and write-debounce count ([go/watcher/watcher_test.go](go/watcher/watcher_test.go)). Cross-kind pairs: 0 of 6 |
| Apply / undo | [go/forest/forest.go](go/forest/forest.go) `ApplyManifest`; session pointers above | manifest: `Dir` + `Entries[]` (`Existed`, `BackupFile`, `Mode`). Session: `pending`, `lastBackups` | one plan function, 4 steps (223–299), plus `rollbackRenames` 306 and `UndoFromBackups` 326. Session effect of undo is [go/mcp/tools.go](go/mcp/tools.go) 1346 | step-failure × files, plus the 16 session shapes | step 3 failure rolls back; steps 1–2 return with the staging dir still on disk. Undo restores content bytes only | `5790ba1`; `0b02c94` (nine apply/undo/race fixes, T41–T49) | stale preflight, partial rename rollback, empty-file undo, mode preserve ([go/forest/backup_test.go](go/forest/backup_test.go)); partial session undo ([go/mcp/apply_partial_undo_test.go](go/mcp/apply_partial_undo_test.go)). Staging-dir leak on step 1 or 2: no test. Undo then index: no test |
| Git commit index | [go/gitindex/indexer.go](go/gitindex/indexer.go) `Indexer` | `store`, `repo`. Progress is rows in sqlite (`IsCommitIndexed`), not a field | `EnsureCommitIndexed` 41 (check, register, parse, mark). Callers: `Load` goroutine ([go/model/model.go](go/model/model.go) 207) and `handleGitIndex` ([go/mcp/tools.go](go/mcp/tools.go) 4351) | idle / walking / marked-per-commit. No in-flight flag, no mutex (`rg sync.Mutex` on `go/gitindex` is empty) | one walker, re-entering `EnsureCommitIndexed` is idempotent when the commit row exists | `04e5849` routed historic blobs through the parse guard | `TestIndexHead`, `TestIndexHeadIdempotent`, `TestIndexRange`, `TestIndexRangeIdempotent`. Concurrent walk and close-during-walk: no test |
| Summariser | [go/summary/queue.go](go/summary/queue.go) `QueueRunner`; snapshot in [go/model/summary.go](go/model/summary.go) | `costTot`. Work list is a local slice captured once (summary.go 66). Persisted outcome is `symbol_summaries` / `summary_failures` | `Run` 91, `processOne` 109, `OnResult` / `OnFailure` | running / cost-capped / drained. A symbol that exhausted retries has a failure row and still needs a summary | one pass over the slice taken at start, then the goroutine exits (summary.go 63–65, 76–78) | introduced `35066c2`; no later lifecycle fix in `git log` for this file | [go/summary/summary_test.go](go/summary/summary_test.go) is JSON extraction (6 tests). `QueueRunner` transitions: 0. [go/model/summary_race_test.go](go/model/summary_race_test.go) covers the vector map only |
| LSP client (reported) | [go/lspclient/lspclient.go](go/lspclient/lspclient.go) `Client`; [go/lspclient/pool.go](go/lspclient/pool.go); [go/lspclient/jsonrpc.go](go/lspclient/jsonrpc.go) `conn` | `cmd`, `opened` version map, `conn.pending`, `conn.done`, pool `clients` | `NewClient`/`initialize`, `ensureOpen` 146, `Close` 288, pool `Get` 34 and `Close` 66 | process up/down × documents opened × handshake done, with no enum | start, initialize, didOpen/didChange, shutdown | none counted; this pass does not propose a change | pool nil command, missing binary, `TestPoolClose`, location parsing. Crash, double `Close`, dead client reused: no test |

`pending` writers, by reading: [go/mcp/tools.go](go/mcp/tools.go) 117, 251, 920, 1073, 1259, 1335, 1480, 2030, 2101, 2267, 2404, 3523, 3606, 4634; [go/mcp/migrate_pattern.go](go/mcp/migrate_pattern.go) 133; [go/mcp/promote_constant.go](go/mcp/promote_constant.go) 164; [go/mcp/extract_to_env.go](go/mcp/extract_to_env.go) 119. That is 17. Two of them clear it (parse rebind, successful apply). The other fifteen replace it.

### Session shapes

`Handler` can hold any combination of `model`, `release`, `pending`, and `lastBackups` ([go/mcp/server.go](go/mcp/server.go) 63–70). The handlers produce five live shapes:

1. Bound, no preview, no undo — after `parse` ([go/mcp/tools.go](go/mcp/tools.go) 128–129).
2. Preview, no undo — a transform assigns `pending` and leaves `lastBackups` nil.
3. Applied — `pending` nil, `lastBackups` set (1335, 1311).
4. Preview while an undo manifest still exists — a later transform assigns `pending` and does not touch `lastBackups`.
5. Partial apply — content was written, a rename then failed, `pending` stays set and `lastBackups` is set (1308–1311, return at 1319). Same pointer shape as 4.

`Close` nils `model` and `release` and leaves `pending` and `lastBackups` ([go/mcp/server.go](go/mcp/server.go) 97–104). Three further shapes are reachable in the struct (pending, backups, or both, with a nil model). The registry drops the handler, so the next tool call builds a new one. `handleApply` calls `h.model.LockApply` whenever `pending` is non-nil (1294–1295), which is a nil dereference on a closed handler that still holds a preview.

### Watcher kind versus the index

Inside one debounce window the first kind sticks ([go/watcher/watcher.go](go/watcher/watcher.go) 218–220). `EventKind` has 3 values, so 6 cross-kind pairs flush as the earlier kind. The pair that leaves a stale row: Modified (or Created) then Removed. The flush says the file changed; `parseAndIndexFile` returns on `ReadFile` error and does not call `RemoveFile` ([go/model/model.go](go/model/model.go) 633–636). A real removal that arrives as its own event is deleted (`TestRealRemovalStillDeindexes`). A removal folded into an earlier kind is not.

The same family already shipped once. `ApplyWithBackup` renames over the target, kqueue reports a removal for a path that still exists, and believing it dropped the file from the index one debounce later ([go/model/model.go](go/model/model.go) 586–597, commit `fcbbf19`). The comment in [go/model/apply_removal_test.go](go/model/apply_removal_test.go) 20–23 says every earlier test finished inside the debounce, which is why the bug stayed green.

`ShouldParse` false takes the same early return (645–647) and leaves the previous row in place. `TestParseGuardSkipsOversizedFile` loads an ephemeral model of a file that was never indexed, so it does not pin the stale-row case.

### Apply is a plan, undo skips the index update

`ApplyWithBackup` is four steps with a different cleanup at each failure ([go/forest/forest.go](go/forest/forest.go) 213–299). Step 3 rolls back. A failure while staging (257) or backing up (271) returns the error and leaves `paths.NewApplyDir` on disk.

`handleApply` calls `ReindexNow` so the next preview does not race the watcher (1324–1338). `handleUndo` restores bytes and clears `lastBackups` (1346–1360) and does not call `ReindexNow`. The store keeps the applied text until a watcher event lands. The comment on `ReindexNow` (412–417) says that window is why a following apply failed `ErrStaleContent`.

### Background work has no owner

`Load` starts `IndexHead` in a goroutine (207–211) and, when `SAWMILL_SUMMARISE=1`, `runSummariserBackground` (214–215). That goroutine uses `context.Background()` ([go/model/summary.go](go/model/summary.go) 55) and a slice taken once; the comment at 63–65 says symbols indexed later wait for the next `Load`. `Close` waits for `runManager` only (307–311), then closes the git store and the sqlite store (321–324). It does not cancel or join the other two goroutines. A second `Close` closes `done` again and panics. `Handler.Close` is idempotent and pinned ([go/daemon/session_test.go](go/daemon/session_test.go) 77–81). `model.Close` is not.

`Release` decrements `refs` with no floor and, whenever `refs <= 0`, overwrites `timer` without stopping the previous one ([go/modelpool/modelpool.go](go/modelpool/modelpool.go) 72–83). The callback looks the entry up again, so two timers on one generation close it once. A timer from an over-release can still observe a later generation that has already gone idle and close that model early. Session code releases once under `h.mu`. The extra `Release` is representable and untested. There is no `go/modelpool` test file.

`handleGitIndex` walks the same `Indexer` the background `IndexHead` walks. The type has no mutex. `EnsureCommitIndexed` is idempotent only after `MarkCommitIndexed` (107). Two overlapping walks both observe "not indexed".

## Security-sensitive (reported, no target)

LSP is a subprocess wire protocol. `Pool.Get` returns the cached `*Client` for `(language, root)` and never notices a dead process ([go/lspclient/pool.go](go/lspclient/pool.go) 51–62). `Client.Close` calls `cmd.Wait` (298–299) with no `sync.Once`; a second `Close` waits on a process that was already waited on. `conn` drops notifications when the 64-buffer is full ([go/lspclient/jsonrpc.go](go/lspclient/jsonrpc.go) 166–169), which is how diagnostics are collected. Document state is `opened map[string]int` with didOpen/didChange and no didClose (146–170).

Path confinement (commits `1a316cb`, `b3ca3ea`, `a518a69`) is a predicate on writes and HTTP headers, not a lifecycle. Left alone.

## Candidates

Ranked by how much of the bug history and the representable-vs-legal gap they account for. Shares are counts of named commits and of untested transitions, by reading, not a profile.

### Ratchet — characterisation table in `make test`

Before any rewrite, a table test drives the transitions that exist today and records the resulting state as literals:

- Watcher: each of the 9 `(first kind, later kind)` pairs in one debounce window, and the flushed kind.
- Manager: Modified then delete inside the window, and whether `FileAccessors` still lists the path (today's code keeps it). Lone delete drops it (already pinned).
- Session: the five live shapes after parse, preview, apply, preview-again, and partial rename, as nil/non-nil of `pending` and `lastBackups`. Undo's index contents before any sleep.
- Pool: `Get`/`Release` to idle, `Get` again before the timeout, `CloseAll`. A second `Release` on an idle entry, recording today's extra timer.
- Model: one `Close` while an `IndexHead` goroutine is in flight, recording that `Close` returns without joining it. Do not call `Close` twice in this test until the idempotent-close candidate lands; today's second call panics.

Acceptance: the test is part of `go test ./...` via [Makefile](Makefile) line 16. Expected cells are literals taken from this record. A later candidate that changes a cell updates that literal in the same commit. No numeric tolerance: these observations do not have a spread.

### 1. Watcher flush kind and a missing file — design

Symptom: transitions inside the debounce handler; an illegal pair (Modified then Removed) is representable and flushed as Modified. Accounted history: the seven index/watcher commits, including `fcbbf19`, which was the same "believed the wrong event" failure. Coverage: 0 of 6 cross-kind pairs.

The flush kind becomes a pure function of the events in the window, with Removed dominating, and a reparse whose `ReadFile` fails removes the row. Owner decision: this changes which index updates a burst of filesystem events produces, which is user-visible search behaviour. Trade-off: a delete-and-recreate inside 100 ms must still reparse when the path exists (the stat guard at model.go 600–602 stays). The kill-and-recover check is the characterisation cell for `(Modified, Removed)` moving from "row remains" to "row gone", with no sleep.

### 2. Undo's effect on the index, and the partial-apply shape — design

Symptom: execution plan; two session stories share one pointer shape (shapes 4 and 5). Accounted history: `0b02c94` (nine fixes) and `5790ba1`. `ReindexNow` exists because the apply path already hit the stale-preview window (model.go 412–417); undo does not call it (tools.go 1346–1360).

Owner decision: undo uses the same `ReindexNow` as apply, and a rename that fails after content is written is its own phase so a later preview cannot be confused with it. Trade-off: undo blocks the session until the manager has reparsed, as apply already does. The check is: when `handleUndo` returns, `FileAccessors` shows the restored bytes, and the partial-apply phase refuses a second `apply` of the same pending with a distinct error from `ErrStaleContent`.

### 3. One owner for model shutdown — design

Symptom: lost-update shape and an execution plan (the summariser) beside the manager loop. Fields tracking the two goroutines: 0. `Close` joins: 1 goroutine (`runManager`). Accounted history: no fix commit yet. The neighbouring evidence is the wedge series (`8f7030e`, `04e5849`) on this same process.

`IndexHead` and the summariser run under the manager's context. `Close` cancels that context, joins both, then closes the stores, and a second `Close` is a no-op. Owner decision: shutdown can cut a summariser call short, and git indexing stops instead of racing `Store.Close`. The check is a test where `Close` returns only after both goroutines have exited, and a second `Close` returns the same way. A kill mid-summary still converges on the next `Load` because a symbol with no summary row is still a candidate (store.go `SymbolsNeedingSummary`); pin that.

### 4. Session phase enum — mechanical

Symptom: flag soup on `Handler` (16 shapes, 5 intended). Depends on the ratchet. Replace the four pointers with one phase value whose variants carry the pending changes and the manifest. Transitions stay the ones the characterisation table records, including today's partial-apply behaviour, until candidate 2 changes that cell on purpose. `Close` drops the phase, so a nil model with a live preview is unrepresentable. No user-visible change on the five live shapes. Guard: the table test.

### 5. Idempotent `Close` and a floored `Release` — mechanical

Symptom: illegal counts (`refs < 0`, stacked timers, double `close(done)`). Depends on the ratchet. `model.Close` uses `sync.Once` for the shutdown sequence that candidate 3 may later extend. `Release` does not move `refs` below 0 and does not arm a second timer. Observable behaviour of a matched Get/Release pair stays as the table recorded. The extra-`Release` cell changes from "another timer" to "no-op", and that is the whole behaviour change. Guard: the pool rows of the table test.

## Seen, not examined

- `auto_fix` ([go/mcp/auto_fix.go](go/mcp/auto_fix.go) 127–212) is a request-scoped observe-and-step loop with tests for clean, stuck, cycle, and iteration limit. It is rerun from the start on the next call. A plan is the right shape there.
- Parse quarantine ([go/forest/parse_quarantine.go](go/forest/parse_quarantine.go)) is a process-global content-hash set with a FIFO cap. Two states per hash. `QuarantinedCount` is not on `index_status`.
- Tree cache LRU, fd-budget logging, and the HTTP server's own connection handling. The session reaper is covered above; the transport is the library's.
- Write volume and steady-state cost. Different lenses.

## Filed

2026-12-06, via bullseye, on this branch. Each candidate depends on the ratchet.

| Record | Target | Label |
|---|---|---|
| Ratchet | 🎯T99 | characterisation table in `make test` |
| Candidate 1 | 🎯T100 | design |
| Candidate 2 | 🎯T101 | design |
| Candidate 3 | 🎯T102 | design |
| Candidate 4 | 🎯T103 | mechanical |
| Candidate 5 | 🎯T104 | mechanical |

No existing target already covered these defects, so none of the six was folded into an older id. Left in place, and named from each new target: 🎯T2 (channel-actor manager), 🎯T11 (lazy commit indexing), 🎯T40.1 (summariser rows), 🎯T41, 🎯T45, and 🎯T47 (earlier undo and partial-apply fixes, achieved), 🎯T58 (descriptor budget), 🎯T89 (two sessions share one pool entry), 🎯T96 (debounce test honesty).
