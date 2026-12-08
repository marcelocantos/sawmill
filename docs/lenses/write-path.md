# Write path — pass record

Date: 2026-12-08. Lens: write-path, version 2.
Product kind: daemon with a local SQLite store (working-tree index plus a git AST index). Applies: yes.
Mode: analysis. No product code changed. Targets below are not filed: this pass was told not to call bullseye write tools.

## Baseline

Unit of work, three of them:

- Cold index: one source file parsed into an empty store, amortized over 1,000 files. This is `incrementalParse` plus one `RecomputeImportance`, which is what `Load` does after it opens the store.
- Reindex: one changed file through `parseAndIndexFile`, the function the watcher manager calls. The store already held the 1,000-file corpus (5,000 symbols).
- Git: one commit indexed by `gitindex.IndexHead` / `EnsureCommitIndexed`. The commit contains the same 1,000 files.

Corpus: 1,000 deterministic Go files written by `corpusFile` in [go/model/writepath_lens_test.go](go/model/writepath_lens_test.go). 235,900 source bytes. Each file is a struct type and two functions, one of which calls the other and `fmt.Println`. The cold index stored 5,000 symbols and 7,000 refs. The git index stored 80,000 AST nodes.

The harness opens `store.Open` and `gitindex.Open` on paths under `t.TempDir`. It does not call `model.Load` (that creates `~/.sawmill/stores/<hash>/store.db`) and it does not start or restart the daemon. `go test` is not the release binary; it calls the same functions the release binary calls.

Command, from `go/`, `GOWORK=off`:

```
go test -tags writepathlens -count=1 -timeout 30m -v -run '^TestWritePathLens$' ./model
```

cv job 606, pool `default`, label `sawmill write-path lens`, exit 0. Three runs in that process. Jobs 603–605 failed in the harness (compile, `proc_pid_rusage` linkage, summary row id) and are not measurements.

`make test` does not pass `-tags writepathlens`. The harness files are built only with `writepathlens && darwin && arm64`.

Engine, read back from the connection after `Open`: `journal_mode=wal`, `page_size=4096`, `synchronous=2` (FULL), `wal_autocheckpoint=1000`. The product never sets `synchronous`; FULL is SQLite's default. `SAWMILL_SUMMARISE` and `SAWMILL_EMBED_MODEL` were unset, so the shipped index path writes no summary rows and no embedding rows.

Counters: `ri_logical_writes` and `ri_diskio_byteswritten` from `proc_pid_rusage` (`RUSAGE_INFO_V4`), differenced around each phase. Commits from SQLite's commit hook. WAL frames from a wal hook that counts `nFrame` deltas and then calls `sqlite3_wal_checkpoint` at the connection's existing autocheckpoint threshold. Registering a wal hook replaces SQLite's default hook, so the harness hook is what performs those checkpoints. The working-tree store's pool is pinned to one connection so that hook sees every commit; `gitindex.Open` already pins one connection. Schema creation is outside the unit windows. A passive checkpoint runs at the end of open so the unit starts from an empty frame count.

Physical bytes are higher than issued bytes in every unit. The kernel flushed them. This is not the deferred-zero case the lens allows.

Payload is the text the staged extractor handed to the store: source bytes, plus symbol name, kind, signature, doc and evidence, plus ref name and kind. 701,802 bytes for the corpus. Importance writes derived floats and adds no payload. Amplification below is issued bytes divided by that payload.

### Cold index, 1,000 files

| Run | Issued | Physical | Commits | WAL frames | Checkpoints | ms |
|---|---:|---:|---:|---:|---:|---:|
| 1 | 188,876,432 | 250,609,664 | 3001 | 39,449 | 39 | 2116 |
| 2 | 188,823,184 | 250,638,336 | 3001 | 39,450 | 39 | 6400 |
| 3 | 189,245,072 | 250,626,048 | 3001 | 39,447 | 39 | 6240 |

Spread, issued: 421,888 bytes (0.22%). Physical spread: 28,672. Commits and checkpoints did not move. Frame spread: 3.

Per file (divide by 1,000): 188,823–189,245 bytes issued, 250,610–250,638 bytes physical, 3.001 commits, 39.447–39.450 frames, 0.039 checkpoints. Payload 702 bytes per file. Amplification 269.1–269.7× payload, 800–802× source bytes.

Commits are three per file (file row, symbols, refs) plus one importance pass for the whole corpus. That matches the code: `UpsertFile` is its own autocommit, `UpdateSymbols` commits, `UpdateRefs` commits, and `Load` calls `RecomputeImportance` once after the walk.

### Stage split, cold path

A second store, same corpus, calling `UpsertFile`, `UpdateSymbols`, `UpdateRefs` and one `RecomputeImportance` with the counters reset around each call. Summaries were left off. The stage pass ran after the reindex touch, so one file was 12 bytes longer (`\n// reindex\n`). Commit count still matched the cold path exactly (3001). Frames matched within 4 (39,449 / 39,449 / 39,451 against the cold 39,449 / 39,450 / 39,447). Issued bytes of the stage sum sit inside the cold spread. Shares below use run 1, whose frame count equals the cold run.

| Stage | Issued (run 1) | Share | Commits | Frames | Checkpoints | Payload |
|---|---:|---:|---:|---:|---:|---:|
| files (source row) | 18,809,976 | 10.0% | 1000 | 3,737 | 5 | 235,912 |
| symbols (row + FTS) | 109,866,000 | 58.3% | 1000 | 23,220 | 23 | 387,000 |
| references | 56,836,816 | 30.1% | 1000 | 12,198 | 10 | 78,890 |
| importance | 3,093,640 | 1.6% | 1 | 294 | 1 | 0 |
| summaries | 0 | 0 | 0 | 0 | 0 | 0 |
| sum | 188,606,432 | 100% | 3001 | 39,449 | 39 | 701,802 |

Issued ranges across the three runs: files 18,809,976–19,035,256; symbols 109,866,000–110,324,752; references 56,836,816–57,049,808; importance 3,089,544–3,110,024. Commits did not move.

Symbol writes are the byte cost. `EXPLAIN QUERY PLAN` on `SELECT name FROM symbols WHERE importance > 0 ORDER BY importance DESC LIMIT 5` uses `idx_symbols_importance`. The FTS query `symbols_fts MATCH 'Fn'` scans `symbols_fts`. Those indexes are used. Dropping them is not a finding.

Summaries, enabled alone after the cold index: one `UpsertSummary` of 64 summary bytes plus one kg edge. Every run: 20,600 bytes issued, 1 commit, 5 frames, 0 checkpoints. Physical 32,768 / 32,768 / 49,152. The shipped indexer does not call this unless `SAWMILL_SUMMARISE=1`.

### Reindex one changed file

`parseAndIndexFile` on the 1,000-file store after appending a comment. The stored source grew, so the call did write.

| Run | Issued | Physical | Commits | Frames | Checkpoints |
|---|---:|---:|---:|---:|---:|
| 1 | 2,678,976 | 2,703,360 | 4 | 348 | 0 |
| 2 | 2,670,760 | 2,707,456 | 4 | 347 | 0 |
| 3 | 2,633,752 | 2,650,112 | 4 | 341 | 0 |

Issued spread: 45,224 bytes. Four commits: file, symbols, refs, importance.

A second `RecomputeImportance` immediately afterwards, same store: 2,464,680 / 2,448,296 / 2,435,912 bytes issued, 1 commit, 295 / 295 / 291 frames, 0 checkpoints. That is 92.0% / 91.7% / 92.5% of the reindex's issued bytes. The frame remainder (53 / 52 / 50) is the file, symbol and ref rewrite. On the cold path the same importance call is 1.6% because it runs once per thousand files. On the watcher path it runs once per file.

### One git commit

| Run | Issued | Physical | Commits | Frames | Checkpoints | ms |
|---|---:|---:|---:|---:|---:|---:|
| 1 | 291,124,144 | 372,740,096 | 1002 | 57,492 | 56 | 7534 |
| 2 | 291,238,832 | 372,740,096 | 1002 | 57,492 | 56 | 7120 |
| 3 | 292,017,072 | 372,740,096 | 1002 | 57,492 | 56 | 8224 |

Issued spread: 892,928 bytes (0.31%). Physical bytes did not move. 1,002 commits is `RegisterCommitFiles`, one `IndexBlob` per file, and `MarkCommitIndexed`. Amplification against 235,900 source bytes: 1,234–1,238×. Per source file in the commit: 291,124–292,017 bytes issued, 1.002 commits, 57.492 frames, 0.056 checkpoints. 80,000 nodes, so about 3,639–3,650 issued bytes per node.

This one commit costs more issued bytes than the entire cold working-tree index.

### Storage per 1,000 files

Working-tree store, `db` + `-wal` + `-shm`, after schema creation and before the index: 571,488 bytes in every run. After the cold index, before close: 10,889,504 / 10,897,720 / 10,873,072. Growth: 10,318,016 / 10,326,232 / 10,301,584 bytes (spread 24,648).

`dust -d 1 -x` after `Close` reports the retained directory as 6.0 MiB, all of it `store.db`. The WAL is gone after close, which is why the retained size is under the pre-close total. Retained size per 1,000 files: 6.0 MiB. Source was 235,900 bytes.

Git index, before close: 16,077,792 bytes in every run. `dust` after close: 11 MiB, all of it `gitindex.db`.

Reindexing one file did not change the pre-close working-tree size in any run (the WAL recycled inside the existing file).

### What the harness does not include

Recovery. No process was killed. Today's durability window is one SQLite transaction under `synchronous=FULL`: a crash drops the in-flight statement, and a commit is intact. Time to serve after a kill was not measured.

`model.Load`, the fsnotify watcher, the manager goroutine, and `IndexHead`'s background goroutine. The harness calls the functions those paths call.

Embedding writes (`SAWMILL_EMBED_MODEL` unset). Summary writes on the shipped path (unset); the single `UpsertSummary` above is the stage enabled alone.

## Candidates

Ranked by measured share. Byte shares are of the cold issued bytes unless the unit is named.

### Ratchet — ceilings in the gate

Before any write-path change, a test drives the real write functions into a temporary store and asserts issued bytes, commits, WAL frames and checkpoints. Tolerance is the spread below, added to the max, so a move smaller than the noise does not fail and a move larger does. Commits did not vary; their ceiling is the measured count.

| Unit | Metric | Max | Spread | Ceiling |
|---|---|---:|---:|---:|
| Cold, 1,000 files | issued bytes | 189,245,072 | 421,888 | 189,666,960 |
| Cold, 1,000 files | commits | 3001 | 0 | 3001 |
| Cold, 1,000 files | WAL frames | 39,450 | 3 | 39,453 |
| Cold, 1,000 files | checkpoints | 39 | 0 | 39 |
| Reindex, 1 file on this corpus | issued bytes | 2,678,976 | 45,224 | 2,724,200 |
| Reindex, 1 file | commits | 4 | 0 | 4 |
| Reindex, 1 file | WAL frames | 348 | 7 | 355 |
| Git, 1 commit of this corpus | issued bytes | 292,017,072 | 892,928 | 292,910,000 |
| Git, 1 commit | commits | 1002 | 0 | 1002 |
| Git, 1 commit | WAL frames | 57,492 | 0 | 57,492 |
| Git, 1 commit | checkpoints | 56 | 0 | 56 |
| Working-tree growth, pre-close | bytes | 10,326,232 | 24,648 | 10,350,880 |

The 1,000-file, three-run harness took about 107 seconds in job 606 and is darwin/arm64 only. `make test` is `go test ./... -count=1 -race` and runs on every push. Putting this harness in that command adds minutes under the race detector. The ratchet target is a smaller fixed N of the same `corpusFile` shape, in `make test`, with ceilings of (per-file cold max + per-file spread) × N plus the one-time importance cost measured here (max 3,110,024 bytes issued, 1 commit, 296 frames). N is the largest that stays a few seconds under `-race`. The 1,000-file numbers above stay the record of the full unit. A change that only wins on the 1,000-file shape and not on the small N has not moved the ratchet.

The recovery half of the lens ratchet is part of this target and was not run. It lands with the first candidate that widens the loss window. The assertion is the one the candidate names.

### 1. Three commits per file — mechanical

Symptom: one transaction per event. [go/model/model.go](go/model/model.go) `incrementalParse` calls `UpsertFile`, then `UpdateSymbols`, then `UpdateRefs`. `UpsertFile` is a single `Exec` ([go/store/store.go](go/store/store.go) around the files insert). The other two each `Begin` and `Commit`. Measured share of cold commits: 3,000 of 3,001. Under `synchronous=FULL` that is 3,000 WAL syncs per 1,000 files. The file stage turns 236 KB of source into 3,737 frames (about 15.3 MB of page bytes) across 1,000 commits, so most of that stage is pages and commit overhead around a small blob.

One transaction per file, holding the file row, the symbols, the FTS rows and the refs, leaves the crash window at one file. It also removes a real hole: `incrementalParse` treats a matching content hash as "already indexed" and returns. A crash after the file commit and before the symbol commit makes the next `Load` skip a file that has no symbols. One transaction makes that state unreachable. No user-visible change on a clean run. Byte savings from packing the three transactions together were not measured; the ratchet locks commits and issued bytes, and only a measured drop counts.

Depends on the ratchet. Guard: cold commits per 1,000 files move from 3001 to 1001 (1,000 file transactions plus the one importance commit), and issued bytes stay under the ceiling until a measured run lowers the ceiling.

### 2. PageRank on every watcher file — design

Symptom: updating an aggregate per event. `parseAndIndexFile` calls `RecomputeImportance` after every file ([go/model/model.go](go/model/model.go)). That function updates every symbol's `importance` in one transaction ([go/store/importance.go](go/store/importance.go)). Measured share of the reindex unit: 92% of issued bytes, 1 of 4 commits, about 295 of about 345 frames. On this corpus that is 2.44–2.46 MB to record a one-line edit. The cold path pays it once (1.6%).

The rank is a tie-breaker on FTS search (weight 0.5 in `SearchCode`). Recomputing once after the manager drains the events already queued keeps the rank current when the manager next blocks, which is what a caller of `ReindexNow` already waits for. A search that runs while the burst is still being applied can see the previous ranks. Owner decision: that staleness is acceptable. Trade-off to pin: after `ReindexNow` returns, ranks equal a full recompute, and a search issued mid-burst is allowed to see the pre-burst ranks. This does not widen the durability window; the source file is already on disk. Kill-and-recover is unchanged.

Depends on the ratchet. The reindex issued-byte ceiling is what moves, from up to 2,724,200 down by about the importance cost (about 2.4 MB of the 2.6 MB).

### 3. `synchronous=FULL` on a derived index — design

Symptom: synchronous durability the caller did not ask for. Measured `PRAGMA synchronous` is 2. The product sets `journal_mode=WAL` and leaves the sync mode alone. Every commit fsyncs the WAL. The cold unit does 3,001 of those. The git unit does 1,002. Physical bytes at or above issued bytes is that flush reaching the disk.

The working tree and the git objects are the copies that cannot be rebuilt from the index. The index is rebuilt by `incrementalParse` from content hashes, and a git blob is skipped once `IsIndexed` is true. `synchronous=NORMAL` in WAL mode syncs at checkpoint rather than at every commit. The loss window widens from the in-flight transaction to the frames not yet checkpointed. At the measured rate that is up to the 1,000-frame autocheckpoint: about 25 cold-path files (39 frames per file), or about 17 git blobs (57 frames per file). Owner decision. The pin is a kill after a commit and before the next checkpoint: those units are absent or partial, nothing else is duplicated or corrupt, and the next open fills them by the existing hash / blob-SHA checks.

Depends on the ratchet. Issued bytes may not move much if the same pages are written; the commit sync is the cost this candidate is about. The ratchet still locks issued bytes so a sync-mode change cannot quietly increase them. Checkpoints stay in the assertion.

### 4. Every AST node of every blob — design

Symptom: write-heavy indexing. `EnsureCommitIndexed` parses each blob and `IndexBlob` inserts every tree-sitter node in its own transaction ([go/gitindex/indexer.go](go/gitindex/indexer.go), [go/gitindex/store.go](go/gitindex/store.go)). One commit of this corpus: 291–292 MB issued, 372,740,096 bytes physical, 57,492 frames, 56 checkpoints, 1,002 commits, 80,000 nodes, 11 MiB retained. That is the largest unit in the pass, larger than the whole cold working-tree index, for 236 KB of source.

Owner decision: what historic queries have to keep seeing. Storing symbols instead of every node, or storing nodes only for files a query has touched, changes the git index schema and the queries in [go/gitindex/query.go](go/gitindex/query.go). Trade-off: structural SQL over unopened history goes away or gets slower. A kill mid-commit already leaves the commit unmarked (`MarkCommitIndexed` is last), so a narrower schema does not by itself widen the durability window. Batching many blobs into one transaction would widen the redo window from one blob to the batch; that part is the same design class as candidate 3 and needs the same kill test. This pass did not measure a schema variant, so there is no after number.

Depends on the ratchet. The git issued-byte ceiling is the number that has to come down, from up to 292,910,000.

## Seen, not examined

- Embeddings and summary vectors. Off unless `SAWMILL_EMBED_MODEL` is set. Not on this path.
- The summary queue when `SAWMILL_SUMMARISE=1`. One summary row costs 20,600 bytes issued and 5 frames. Five thousand of those would dwarf the cold index. Not measured as a batch, because the shipped default does not run it.
- Source bytes cached in `files.source` for owned files. 236 KB of the retained 6.0 MiB. The file stage's 18.8 MB issued is mostly frames around that blob (candidate 1), not the blob itself.
- fsnotify, the debounce window, and steady-state cost while idle. Other lenses.
- Logging. No per-file log write showed up as its own stage; the counters moved inside the store calls.

## Targets to file

Filed. See Filed below. Ratchet first. Each candidate depends on the ratchet. Design targets need an owner decision before anyone implements them.

| Order | Class | Target |
|---|---|---|
| Ratchet | mechanical | Per-unit ceilings above, in `make test`, on a fixed smaller corpus of the same shape. Recovery test arrives with the first change that widens the loss window. |
| 1 | mechanical | One transaction per file for the file row, symbols, FTS and refs. Commits per 1,000 files from 3001 to 1001. |
| 2 | design | Recompute importance once per watcher burst. Reindex issued bytes drop by about the 2.4 MB importance rewrite. Owner decision. |
| 3 | design | `synchronous=NORMAL` on the derived stores. Loss window up to one autocheckpoint. Owner decision. |
| 4 | design | Stop writing every AST node for every git blob, or batch those writes knowingly. Git issued bytes for this commit are 291–292 MB. Owner decision. |

## Filed

2026-12-08, via bullseye, on this branch. Each candidate depends on the ratchet.

| Record | Target | Label |
|---|---|---|
| Ratchet | 🎯T105 | harness in `make test`, ceilings from this record |
| Candidate 1 | 🎯T109 | mechanical |
| Candidate 2 | 🎯T107 | design |
| Candidate 3 | 🎯T108 | design |
| Candidate 4 | 🎯T106 | design |

No existing target already covered these write costs, so none of the five was folded into an older id. Left in place, and named from the new targets: 🎯T38 and 🎯T38.1 (FTS and search, achieved), 🎯T38.3 (PageRank importance, achieved), 🎯T39.1 (embedding batch throughput), 🎯T39.2 (vector row in the symbol transaction), 🎯T79 (rank and write errors), 🎯T4 (working-tree nodes table), 🎯T6 and 🎯T12 (semantic-git queries), 🎯T10 (relational git nodes), 🎯T11 (when commits are indexed), 🎯T82 (a commit marked indexed without a parsed blob).
