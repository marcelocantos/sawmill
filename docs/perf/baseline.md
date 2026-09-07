# Sawmill performance baseline (🎯T60)

The benchmarks in `go/perf` and `go/model/bench_test.go` cover the paths a
user waits on: parsing a whole repository, building the symbol index cold
and warm, recomputing importance, indexing HEAD into the git index, and the
two heaviest MCP tools, `find_references` and `rename`.

## Running them

```bash
make bench        # run them; raw output lands in bin/bench.txt
make bench-gate   # run them and compare against docs/perf/baseline.txt
make bench-lock   # run them and make the result the new baseline
```

The gate fails in **both** directions. A regression needs a fix; an
improvement needs `make bench-lock` in the same commit as the change that
earned it, because a baseline nobody re-locks stops describing the code and
the next regression only has to stay under the stale number.

## The corpus is a real checkout

Every benchmark runs against a git checkout, not a synthetic fixture:
`SAWMILL_BENCH_CORPUS` if set, otherwise the repository the test binary was
built from. That makes the numbers describe a real repository — and it
means the corpus **moves** as the repository does. So:

- **Timing and allocation counts** are the locked contract, and they are
  only comparable against a baseline recorded on the same machine and the
  same corpus. `make bench-gate` is that comparison. Timings are compared
  as **floors**, not medians: competing load on the machine can only ever
  make a sample slower, so the fastest of the six is the closest thing to
  an uncontended measurement. On this machine, with a large agent fan-out
  running, the mean of a benchmark moved by up to 66% between runs while
  its floor moved by 5%. Allocation counts keep the median; they do not
  vary with load.
- **Corpus-shape metrics** (`files`, `hits`) are reported by the gate and
  never fail it. A jump in one of them is how you find out that a timing
  "regression" is really a bigger corpus.
- **CI** runs every benchmark for one iteration with `-values=false`, which
  checks only that each benchmark named in the baseline still exists and
  still runs. A hosted runner cannot honestly decide anything else: its
  ns/op says nothing about the reference machine, and its corpus is the
  repository at that commit rather than the one the baseline describes.

## Reference machine and corpus

| | |
|---|---|
| Machine | Apple M4 Max, macOS 26.6.2, arm64 |
| Go | go1.26.4 |
| Corpus | this repository at `dd5b64e`, 238 parseable files |
| Recorded | 2026-09-06, `make bench BENCH_COUNT=6` |
| Load during the run | load average ~100 — a large agent fan-out was running throughout. The recorded samples are unchanged, but the gate now compares their floors rather than their medians, which is the part of a contended run worth comparing. A re-lock on a genuinely idle machine would still tighten them. |

## Locked numbers

`docs/perf/baseline.txt` holds the raw `go test -bench` output the gate
compares against. Medians over six samples:

| Benchmark | ns/op | B/op | allocs/op | corpus shape |
|---|---|---|---|---|
| `Parse` | 0.65 s | 452 MiB | 192 k | 239 files |
| `IndexBuildCold` | 1.22 s | 653 MiB | 1,727 k | 239 files |
| `IndexBuildWarm` | 0.01 s | 2 MiB | 9 k | — |
| `RecomputeImportance` | 0.07 s | 2 MiB | 81 k | — |
| `GitIndexHead` | 4.74 s | 740 MiB | 6,822 k | 271 files |
| `FindReferences` | 0.01 s | 0.4 MiB | 6 k | 155 hits |
| `Rename` | 0.84 s | 2,108 MiB | 1,275 k | 15 files |

Two of those are worth reading as findings rather than numbers.
`GitIndexHead` is the slowest thing here by five times — it is what
`model.Load` kicks off in the background on a project's first load — and
`Rename` allocates 2 GiB to preview a change to fifteen files, because
it loads and re-parses every tracked file to find them. Neither was
profiled in this pass.

## Fixes behind these numbers

Two, both found by profiling a whole-corpus parse, both in `dd5b64e`.
Measured over six samples each, before and after, on the same corpus:

| Benchmark | Before | After | |
|---|---|---|---|
| `Parse` | 1.497 s | 0.663 s | −56% |
| `Parse` allocated | 2331.7 MiB | 451.6 MiB | −81% |
| `IndexBuildCold` | 1.484 s | 1.223 s | −18% |
| `IndexBuildCold` allocated | 2537.5 MiB | 675.9 MiB | −73% |
| `IndexBuildCold` allocations | 2.444 M | 1.735 M | −29% |

- **Parsers are pooled.** `gts.NewParser` builds per-parser action
  lookup tables — about 1.5 MB for the Go grammar — and sawmill called
  it once per file. A parser carries no per-document state between
  calls, so idle ones come from a per-language `sync.Pool`. A parser
  whose parse was cut short by the timeout or the cancellation flag is
  not returned to it.
- **Finished trees release their arena.** `Tree.Close` was a no-op
  because gotreesitter trees are GC-managed, so every transient parse
  left its node arena — several megabytes regardless of file size — for
  the collector. `Tree.Release` hands it back for the next parse to
  reuse, and only the four call sites that own their tree outright take
  it. Close stays a no-op for anything reachable through the tree cache
  or a Forest.
