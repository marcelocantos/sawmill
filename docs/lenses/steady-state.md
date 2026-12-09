# Steady-state — pass record

Date: 2026-12-09. Lens: steady-state, version 1.
Product kind: long-running local daemon (HTTP MCP server, one process, launchd). Applies: yes.
Mode: record only. No product code changed. Targets below are filed as design; see Filed. The 10-minute soak is not a mechanical gate.

## What was measured

The question is what this process costs while nothing is happening, and whether a parsed project keeps watching or reindexing when no file changes.

Two processes, both the pinned binary:

- **Installed, no project.** The installed daemon, left as it was. pid 8093, `sawmill serve --addr 127.0.0.1:8765`, parent launchd. Nothing was signalled, restarted, or attached to it. It had no project loaded: the goroutine profile had no `watcher.run`, no `runManager`, no `IndexHead`, and no `store.db` was open. Its CPU and footprint are an unbound process. They are not typical load.
- **Idle with a project bound.** A second copy of that same binary, on `127.0.0.1:18765` with `--debug-addr 127.0.0.1:18766`, `HOME` set to a directory under this worktree's `.lens/home`. It parsed a 40-file fixture that the sample did not touch again. The client connection was closed after `parse`. This is the side-by-side the tree already documents (tree builds stay off the shared port). The copy was stopped at the end of the sample. It never opened `~/.sawmill`. This is the idle-with-a-project measurement.

Disk bytes of a reindex were not remeasured. The 2026-12-08 write-path pass already did that: on a 1,000-file corpus, `RecomputeImportance` was 92.0% / 91.7% / 92.5% of one file's reindex issued bytes ([docs/lenses/write-path.md](docs/lenses/write-path.md)). This pass asks whether that path runs when nothing changes.

## Binary

Pinned binary `/Users/marcelo/.local/libexec/pinned/sawmill/bin/sawmill`, `sawmill version` prints `sawmill 0.20.0`. `go version -m` reports go1.26.1, `-ldflags` with `-X main.version=0.20.0`, `vcs.revision=62fced073ce85afc758c7b0044735d08c8e52217`, `vcs.time=2026-08-31T05:23:40Z`, `vcs.modified=true`. That revision is the tag `v0.20.0` and `origin/master` (`Confine the watcher, bound the descriptor budget`). The file's mtime is 28 Nov 2026. The product commit under this record is `165efdfba6ba48f7e12f15dfef9236781dd0ce63` (2026-12-09, 14 commits after that tag). The running binary is a dirty build of `v0.20.0`, not that commit. It was measured anyway. No tree build was made. `Makefile` already exports `GOWORK=off`.

The process environment from launchd has `HOME=/Users/marcelo` and no `SAWMILL_SUMMARISE` or `SAWMILL_EMBED_MODEL`. The side process had those unset as well, and its `HOME` was the temporary one.

## Method

cv job 743, pool `default`, label `sawmill steady-state sample`, exit 0. Script `.lens/steady-state-sample.py` (not committed). 32 samples, period 60 seconds, from 2026-12-09 18:15:20 to 18:46:23 local (span 1863.5 s). Each sample's idle-wakeup figure is `top -l 2 -s 30 -pid <pid> -stats pid,idlew`, second sample, so 30 seconds of each minute. Host load average during the window moved from 54.6, 52.4, 57.8 to 106.9, 118.3, 95.3. CPU time below is the process's own `ps` time, so that load does not add itself to the number.

The lens asks for three idle runs and a 4-hour slope. This pass followed the brief: one window of at least 30 minutes on the installed process, and Loadmon for anything longer. The spread below is minute to minute inside that window.

Loadmon is `GET http://127.0.0.1:18746`. Workload key `svc:sawmill`. A process minute is stored only when that minute was notable (100 ms of CPU, 1 MiB of disk or network, or at least 64 MiB of memory that moved 10%). This process is under all three, so `series?from=<process start>` returned 0 rows at step 60. The 5-second series is the last hour, kept in memory.

## Baseline — installed daemon, no project loaded

The installed daemon was measured unbound. No project was loaded, so the 0.618 CPU-seconds per hour and the flat 22 MB footprint below are not typical load. The bound copy, in the next section, is the idle-with-a-project number (0.077 CPU-seconds per hour, blocked in `kevent`, store unchanged).

Up since the log line `2026/12/09 05:57:56` (`sawmill HTTP MCP server listening`). At the last sample, `ps` etime `12:48:35`, CPU time `0:04.41` (4.41 s). Lifetime rate: 4.41 / 46115 s = 0.344 CPU-seconds per hour, startup included.

| | Start of window | End of window |
|---|---|---|
| `ps` time | `0:04.09` (4.09 s) | `0:04.41` (4.41 s) |
| etime | `12:17:32` | `12:48:35` |
| RSS | 31,328 KB | 29,696 KB |
| `footprint` | 22 MB (23,068,672) | 22 MB (23,068,672) |
| `ps -M \| wc -l` | 13 | 13 |
| `lsof \| wc -l` | 25 | 30 |
| children | none | none |
| log bytes | 982,050 | 982,050 |

CPU delta 0.32 s over 1863.5 s = 0.618 CPU-seconds per hour. Across the 31 steps, `ps` moved by 0.00 twice, by 0.01 s twenty-six times, and by 0.02 s three times.

`top` idlew was 0 on all 32 samples. That column is an integer. A wakeup rarer than once per second prints as 0, and each sample covers 30 of the 60 seconds, so this counter does not show the 2-minute sweep. It does show that nothing was waking the process about once a second or faster.

`footprint` was 22 MB on every sample. Spread 0. RSS moved down (31,328 → 30,560 → 29,824 KB), least-squares slope −4,050 KB/hour. The high-water footprint did not follow RSS down and did not grow.

`lsof` lines moved through 24, 25, 28, 29, 30. One snapshot before the loop: 1 DIR, 4 REG, 1 CHR, 15 IPv4, 1 KQUEUE, 2 PIPE, and no path under the fixture. The single kqueue is the Go netpoller. No `store.db` was open. The line count moving is clients on `:8765` coming and going. A parsed tree would have added a descriptor per file; the line count never left the thirties.

Log mtime stayed at the 05:57:56 startup lines. Size 982,050 throughout the window.

A goroutine profile of the installed process at 18:07 local (`http://127.0.0.1:8766/debug/pprof/goroutine?debug=2`, before the window) shows `Server.Start` in `select` for 729 minutes and `reapSessions` parked on its ticker. No `watcher.run`, no `runManager`, no `IndexHead`, no fsnotify frame.

Loadmon, 5-second rows from 18:10:05 to 18:49:14 (471 rows, step 5): `written_bytes` sum 0, `mem_bytes` 23,446,248 on every row, CPU-seconds 0.397. The default last-hour series (17:49 to 18:49, 718 rows) has `written_bytes` sum 0 and `mem_bytes` from 23,151,336 up to 23,446,248, flat once it reached that value. `GET /v1/workloads/svc:sawmill?window=3600` (the handler answered `window: 3600` for a longer request as well): `written_bytes` 0, `read_bytes` 491,520, `mem_bytes` 23,446,248, `cpu_cores` 0.000164. Loadmon's memory number and `footprint`'s 22 MB are different counters; both were flat across the sample window.

No child process in any sample. Nothing exec'd.

## Baseline — bound project, no file changes

Fixture: 40 Go files, 2,230 bytes, one git commit, under `.lens/fixture`. `parse` returned `Parsed 40 file(s)`. The store then sat unchanged for 20 seconds (the script's quiesce) before sample 1. At that point the goroutine profile had `kqueue.read` in a syscall, `watcher.run` in `select` at `watcher.go:168`, and `runManager` in `select` at `model.go:554`. No `IndexHead` goroutine remained. `SAWMILL_SUMMARISE` was unset, so the summariser was not started.

| | First sample | Last sample |
|---|---|---|
| `ps` time | `0:00.03` | `0:00.07` |
| etime | `00:24` | `31:27` |
| RSS | 28,032 KB | 25,472 KB |
| `footprint` | 13 MB (13,631,488) | 14 MB (14,680,064) |
| `ps -M \| wc -l` | 13 or 14 (14 on 12 of 32) | 14 |
| `lsof \| wc -l` | 67 | 67 |
| children | none | none |

CPU delta 0.04 s over the same 1863.5 s = 0.077 CPU-seconds per hour. The 0.03 s already on the clock at the first sample is the startup and the initial index, outside this delta. Non-zero per-minute steps: four minutes at 0.01 s, the rest 0.00. The minutes were at +361 s, +842 s, +1202 s and +1803 s.

`top` idlew was 0 on all 32 samples, same resolution as above.

`footprint` was 13 MB on the samples at 0, 60 and 120 seconds, then 14 MB from 180 seconds through 1863 seconds. The least-squares slope of +1.0 MB/hour is that one bucket step, then a flat line. RSS fell (peak 28,816 KB, then 25,424 KB at +1383 s).

`lsof` lines were 67 on every sample. Snapshot before the loop: 3 DIR, 54 REG, 1 CHR, 2 IPv4 (the two listeners; the parse client was already gone), 2 KQUEUE, 4 PIPE. 43 of those lines name the fixture. The extra kqueue and the fixture paths are the watcher. They stayed open for the whole window; the line count did not climb.

Store files, size and mtime identical on all 32 samples, 528,488 bytes:

| File | Bytes |
|---|---:|
| `store.db` | 245,760 |
| `store.db-shm` | 32,768 |
| `store.db-wal` | 12,392 |
| `gitindex.db` | 204,800 |
| `gitindex.db-shm` | 32,768 |
| `gitindex.db-wal` | 0 |

The fixture's own size and mtime signature (`.git` excluded) was identical on all 32 samples.

Side log: 164 bytes at sample 1 (the listen lines), 218 bytes at sample 32. The extra 54 bytes are one line, `2026/12/09 18:46:57 sawmill: reaped 1 idle session(s)`. Parse was at 18:14:57. The idle timeout is 30 minutes and the sweep is every 2 minutes, so the sweep that noticed was the one at ~32 minutes. That sample's store listing was taken in the same breath and was still the table above. `Release` arms a 5-minute eviction timer; it does not close the store. The process was stopped at 18:46:58, before that timer.

Profile after the last sample, same three stacks: `kqueue.read` in `syscall` for 32 minutes, `watcher.run` in `select` for 32 minutes, `runManager` in `select` for 32 minutes. Goroutine count 23 before and after. The kernel delivered no kevent for those 32 minutes, and the manager took no file event and no reindex request.

Watching was armed. Reindexing did not run. The only timer that fired on this process and left a trace was the session sweep, and the trace was a log line.

## Where the idle time goes

Both processes run `reapSessions` (`daemon.go`, ticker `sessionSweepInterval` = 2 minutes). Each tick reaps sessions idle for `SessionIdleTimeout` (30 minutes) and, when `fdusage.Read` is over half the descriptor limit, logs that. `fdusage.Read` opens `/dev/fd` and calls `getrlimit`. The bound process, which has that sweep and the watcher and no clients, used 0.04 CPU-seconds in 31 minutes.

The installed process also has live clients (15 IPv4 descriptors in the snapshot, `lsof` lines moving all window). `NewStreamableHTTPServer` is created with `WithHeartbeatInterval(30 * time.Second)`, which pings a client that is holding the SSE GET. That heartbeat is why idle SSE streams stay up (commit `a462f4a`, T28). This window did not separate the heartbeat from other client traffic. The whole installed process, clients included, was 0.32 CPU-seconds, idlew 0, log unchanged, no store open.

On a bound project the watcher is fsnotify's kqueue backend. `addDirsRecursive` watches directories; the backend then `Open`s each file in the directory (`watchDirectoryFiles` in fsnotify v1.9.0). The manager blocks on that event channel, on `ReindexNow`, and on `Close`. The debounce timer starts stopped and is reset only when an event is pending. `IndexHead` runs once, in a goroutine, from `Load`, and had exited before the window. The summariser runs only when `SAWMILL_SUMMARISE=1`.

`parseAndIndexFile` does not call `CheckFile` before `IndexFile` and `RecomputeImportance`. A Write that arrived would reindex, and the write-path pass measured that reindex as about 92% PageRank. No Write arrived here: the kevent syscall did not return for 32 minutes. Chmod is ignored in `watcher.go` (an atime update used to schedule a reparse; T58). That filter was not exercised, because no event was delivered at all.

## Candidates

Ranked by what the window actually spent. CPU and disk on the bound process are too small to split further: 0.04 CPU-seconds and 0 store bytes, and the goroutine stacks say the watcher and the manager contributed none of the wakes.

### Ratchet — lock the idle window

Before any change that touches the daemon's idle path, a soak starts the release binary with a temporary `HOME`, parses a fixed 40-file fixture of this shape, waits until the store's sizes and mtimes sit still, drops the client, and holds that for 10 minutes with no writes to the fixture. It fails if:

| Check | Observed here | Ceiling |
|---|---|---|
| CPU time over 10 minutes | 0.04 s in 31 min; per-minute steps 0.00 or 0.01, four of the latter | 0.05 s |
| `top` idlew, each 30 s sample | 0 on 32 of 32, both processes | 0 |
| `footprint` after the first 3 minutes | 14 MB from minute 3 to minute 31, spread 0 | 14 MB (14,680,064) |
| Store size and mtime after quiesce | 528,488 bytes, every file still, including the sample that saw the session reap | unchanged |

The 0.05 s ceiling is above a 10-minute slice of the observed tick pattern (at most two 0.01 s steps in any 10 minutes of this run) and above the 0.013 s a flat 0.077/hour rate would accumulate. idlew's ceiling is the measured value. At this counter's resolution that catches a wakeup about once a second or faster, which is the failure worth locking; the 2-minute sweep stays under it. Footprint's tool reports whole megabytes. The plateau did not flicker.

`make test` is `cd go && go test ./... -count=1 -race` (`Makefile`), and `scripts/hooks/pre-push` runs it. Putting this soak in that command adds 10 minutes of wall clock to every push. What those 10 minutes lock is 0.05 CPU-seconds, an idlew that was already 0, a footprint that did not move, and a store that did not change. That is more gate time than the ceiling protects, and the repository has no slower gate. A tagged test or a cv job spends the same 10 minutes, and the soak's own startup (0.03 s already on the clock before the idle window) is the same order as the idle CPU it would notice. This ratchet is filed as a design target for the owner, not as a mechanical gate. The 4-hour slope the lens describes stays a separate cv job. This pass did not run it. Loadmon will not grow that slope on its own while the process stays under the notable-minute rule.

One window, not ten runs. CPU steps moved (0.00 or 0.01 s). Footprint after the first 3 minutes, and the store's size and mtime, did not move. A mechanical tolerance needs ten runs including some under load, or a quantity that does not move with load, and this soak is one run whose CPU figure did move.

Depends on nothing. The descriptor target below depends on it.

### 1. One descriptor per file while the session is idle — design

Symptom: work that stays armed with no consumer of the events. After `parse` returns and the client is gone, the model stays until the session has had no tool call for 30 minutes, the 2-minute sweep notices, and the pool's 5-minute eviction timer fires. For that whole stretch kqueue holds a descriptor per file. Measured on this fixture: 43 `lsof` lines under the fixture path, 54 REG and 2 KQUEUE, against the unbound daemon's 4 REG and 1 KQUEUE. Those counts were constant for 32 minutes while `kqueue.read` did not return. CPU and store bytes did not move, so on a 40-file tree the cost is the descriptor table.

T58 already took the library trees out of that set, after one model had been measured at 25,620 descriptors, and stopped treating atime updates as edits. What remains is owned files, one descriptor each, for the life of an idle session. This pass did not repeat that measurement on a large owned tree.

Owner decision. Two levers, one outcome (the descriptors go away while nobody is calling tools):

- Watch the directory once (FSEvents, or a kqueue on the directory that does not `Open` each file). Trade-off: events can be coalesced or dropped, so the slow reconcile the lens names has to stay, and T58's containment rules have to hold on the new backend. Pin: a file changed during the idle window is indexed by the time `ReindexNow` returns; a file that was not changed leaves the store's mtime unmoved, which is the check in the ratchet.
- Shorten the 30-minute session hold. Trade-off: the next tool call after a quiet stretch pays `Load` again. Pin: a tool call 31 minutes after `parse`, with no call in between, either still sees the warm model or has a tested cold-load path, and the descriptor count is back to the unbound process's.

This does not change a durability window. The index is derived. The write-path pass already covers what a real file change costs.

Depends on the ratchet. The number that moves is the idle descriptor count for a fixed tree, from the measured 43 fixture-path lines toward the unbound process's count. CPU and store bytes stay inside the ratchet ceilings.

No mechanical candidate. The 2-minute sweep reads a counter the kernel does not notify us about, at a rate the descriptor budget needs. The 30-second heartbeat exists so an idle SSE stream is not reset; this window's idlew stayed 0 with the clients that were actually connected. Neither is a change to make from this pass.

## Seen, not examined

- PageRank on every watcher file. Already measured, 92% of reindex issued bytes, write-path pass, 2026-12-08. The path did not run in this window.
- `parseAndIndexFile` skipping `CheckFile`, which `incrementalParse` does use. Unexercised here. A spurious Write would be a write-path event, and this window had none.
- Embeddings and the summary queue. Off unless the env vars are set. They were unset on both processes.
- Multi-day and 4-hour footprint slope. Loadmon has no retained minutes for this process. The process itself has only been up since 05:57 today. The 31-minute footprint plateau is the slope this pass has.
- Descriptor count of a large owned tree while idle. Only the 40-file fixture was watched.
- The 491,520 read bytes Loadmon attributes to `svc:sawmill` over its latest hour. Writes were 0. The reads were not split by file.

## Targets to file

Filed. See Filed below. The soak is design, not a mechanical gate: 10 minutes of gate time protects 0.05 CPU-seconds and a store that did not change. The descriptor target depends on it. Both need an owner decision before anyone implements them.

| Order | Class | Desired state |
|---|---|---|
| Ratchet | design | The 10-minute soak above, outside `make test`. Owner decision: 10 minutes of gate time protects 0.05 CPU-seconds and a store that did not change. |
| 1 | design | An idle bound project does not hold a descriptor per source file. Owner decision. The measured count on this fixture is 43 fixture-path `lsof` lines, held for 32 minutes with no kevent and no store write. |

## Filed

Filed targets: 🎯T110 (design, 10-minute soak, outside `make test`), 🎯T111 (design, one descriptor per watched file, depends on 🎯T110).

2026-12-09, via bullseye, on this branch. The descriptor target depends on the soak.

| Record | Target | Label |
|---|---|---|
| Ratchet | 🎯T110 | design; 10-minute soak stays out of `make test` |
| Candidate 1 | 🎯T111 | design |

No existing target already covered this idle window, so neither was folded into an older id. Left in place, and named from the new targets: 🎯T58 (descriptor budget, containment, chmod filter, library trees), 🎯T96 (the darwin per-file descriptor curve and the debounce sleeps; a decision that drops one descriptor per owned file updates 🎯T96 in that same change), 🎯T28 (30-second SSE heartbeat), 🎯T105 (write-path byte ratchet). The installed daemon's 0.618 CPU-seconds per hour and 22 MB footprint stay out of both targets: that process was measured unbound.
