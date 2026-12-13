# Test-honesty fixes review, 2026-12-02

Reviewed 5a84890 against local master 7c2ff07. Initial worktree was clean.
Read the review brief, repository CLAUDE.md and shared Go rules. Acceptance
was read using bullseye_query(view=target) for T72, T88 and T93.

## Verdicts

- 🎯T72: confirmed. The test injects userHomeDir, calls NewApplyDir twice,
  checks inequality and stats both directories. Mutation 2767 replaced
  MkdirTemp with `return base, nil`; TestNewApplyDirIsUnique failed with
  `two applies share a backup dir`.
- 🎯T88: confirmed for the acceptance checks inspected. Clean fixture output
  must byte-match the committed golden, which contains fmt, os, strings and
  F's body. MCP assertions include all three Python return bodies and Go's
  `return 2`. Mutation 2767 removed the golden; TestMergeGoFixtures/parallel_imports
  failed with `expected.go: no such file or directory`. The import fix uses
  each side's own declaration offsets rather than ours offsets for theirs.
- 🎯T93: confirmed. The test ranges over the production list, and pins both
  nonempty `0` and unset opt-out behavior. Mutation 2767 bypassed only the
  production container loop; the test reported nil errors for all eleven
  Unix containers. The production list stayed intact during this experiment.

All temporary mutations were restored from HEAD; the renamed golden was
removed. No implementation fixes were made. Existing achieved states remain.

## Commands and evidence

All test commands use `env GOFLAGS=-p=2` in go/ and Pueue's default group.
The new tasks were labelled `sawmill th review 2` with a descriptive suffix.
Each new task was waited on with `pueue wait ID`.

| Pueue | Command | Result |
|---|---|---|
| 2743 | Maker's broken-guard experiment | Maker claim only; not independently used as evidence |
| 2746 | Maker's paths/merge/MCP test | Maker claim only; not independently used as evidence |
| 2758 | go test ./paths ./merge ./mcp -count=1 -race | Prior reviewer record inspected: PASS; 1.507s, 19.845s, 284.228s |
| 2759 | go vet ./... | Prior reviewer record inspected: PASS |
| 2761 | go test ./... -count=1 -race | Prior reviewer record inspected: FAIL; details below |
| 2763 | go test ./forest ./gitindex ./model -count=1 -race -timeout 30m | Baseline launch FAILED before tests; cwd access denied |
| 2764 | go test ./... -count=1 -race -timeout 30m | Killed by reviewer; discarded because mutation overlapped the run |
| 2767 | go test ./paths ./merge -count=1 -race | Expected FAIL on all three mutations |
| 2776 | go test ./paths ./merge ./mcp -count=1 -race | Final restored run: see result below |

Baseline setup used `scratch-root`, then `git worktree add --detach --lock
--reason 'test honesty baseline review' /Volumes/Storage/worktrees/sawmill-th-review-master
7c2ff07`. Task 2763 reported `getcwd: cannot access parent directories:
Operation not permitted` and `go: cannot determine current directory`.
The locked baseline was subsequently unlocked and removed, cleanly.

## Classification of 2761

Classification is **unresolved**, not proven pre-existing and not proven
caused by the branch. The required baseline experiment could not execute.
No claim of merge readiness follows from unchanged package files alone.

- forest/TestParseSourceTimesOutOnPathologicalSource: parse took
  2.352061625s versus 100ms budget and one-second slack.
- forest/TestQuarantineIsKeyedByContent: `parse after edit: parse exceeded
  MaxParseDuration`.
- gitindex/TestIndexHead and TestIndexHeadIdempotent: `reading HEAD:
  reference not found`. These tests open the real repository HEAD, so
  checkout shape is relevant even though gitindex was unchanged.
- model: suite panic after ten minutes, running
  TestParseGuardSkipsOversizedFile (1m36s). A fresh baseline with the requested
  thirty-minute timeout remains necessary.

Forest timing failures plausibly reflect shared load; gitindex plausibly
reflects worktree handling. These are hypotheses, not classifications.
The branch changes paths used by model, so unchanged model source does not
establish independence.

## Limits and continuation

The reviewer mistakenly mutated files while task 2764 was active; that task
was stopped and contributes no acceptance evidence. A clean full suite and
accessible pinned-master comparison remain required before merge. No other
frontier work was undertaken while this review was blocked. No daemon or
installed state was touched; no Sawmill MCP call, push, merge, install,
release or T3 thread organization occurred. Only the requested audit report
is committed. Pueue cleanup removes only the review-owned ids and the three
explicitly inherited ids.

Final restored task 2776 passed: paths 1.436s, merge 15.596s, MCP
406.465s. This supplies fresh green package evidence for all three targets.
Overall review disposition: hold for the blocked baseline comparison and a
clean full-suite result; next action is fix verification access, not merge.
