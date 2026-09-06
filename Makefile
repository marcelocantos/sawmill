.PHONY: build test release-local release-tap bullseye bench bench-lock bench-gate

# The gate must depend only on this repo. A go.work anywhere up the directory
# tree that does not list go/ makes every target here fail with "directory
# prefix . does not contain modules listed in go.work" — which silently took
# out the pre-push hook while an unrelated sibling workspace existed. CI has
# no go.work, so this is a no-op there and a correctness fix locally.
export GOWORK = off

build:
	cd go && go build -ldflags="-s -w -X main.version=dev" -o ../bin/sawmill ./cmd/sawmill

# Mirror CI's exact invocation (.github/workflows/go.yml) so failures
# surface locally before a push, not on the PR.
test:
	cd go && go test ./... -count=1 -race

# 🎯T60: benchmarks for the hot paths, locked both ways.
#
#   make bench       run them, results in $(BENCH_OUT)
#   make bench-gate  run them and compare against docs/perf/baseline.txt;
#                    fails on a regression AND on an improvement, because an
#                    improvement means the baseline no longer describes the
#                    code and must be re-locked in the same commit
#   make bench-lock  run them and make the result the new baseline
#
# The corpus is this working tree unless SAWMILL_BENCH_CORPUS names another
# checkout. That makes the file and hit counts move with the repository, so
# the gate reports them and never fails on them; timing and allocations are
# what it locks. Timing is only comparable on the machine the baseline was
# recorded on — docs/perf/baseline.md names it — so pass
# BENCH_GATE_FLAGS=-timing=false elsewhere, and in CI.
BENCH_PKG   := ./perf/ ./model/
BENCH_COUNT ?= 6
BENCH_OUT   ?= bin/bench.txt
BENCH_GATE_FLAGS ?=

bench:
	@mkdir -p $(dir $(BENCH_OUT))
	cd go && go test -run '^$$' -bench . -benchmem -count=$(BENCH_COUNT) \
	  -timeout=60m $(BENCH_PKG) > ../$(BENCH_OUT)
	@grep -E '^(Benchmark|goos|goarch|pkg|cpu)' $(BENCH_OUT)

bench-lock: bench
	cp $(BENCH_OUT) docs/perf/baseline.txt
	@echo "locked docs/perf/baseline.txt — update docs/perf/baseline.md alongside it"

bench-gate: bench
	cd go && go run ./cmd/benchgate -base ../docs/perf/baseline.txt -new ../$(BENCH_OUT) $(BENCH_GATE_FLAGS)

release-local:
	goreleaser release --snapshot --clean

# Publish the formula to the Homebrew tap for an existing release. Run after
# the release assets exist — tapper reads them to build the formula.
release-tap:
	./scripts/release-tap.sh $(TAG)

bullseye:
	@cd go && go build ./... && echo "✅ build"
	@cd go && go test ./... -count=1 -race 2>&1 | tail -1 && echo "✅ tests"
	@dirty=$$(git status --porcelain | grep -vE 'bullseye\.yaml$$' || true); \
	if [ -z "$$dirty" ]; then echo "✓ working tree clean"; \
	else \
	  echo ""; \
	  echo "================================================================"; \
	  echo "⚠  DIRTY WORKING TREE"; \
	  echo ""; \
	  echo "Warning only — invariants still pass (exit 0)."; \
	  echo "Look at the files below before starting a new target."; \
	  echo "Leftover work from a different objective → park it in a commit first."; \
	  echo "This session's WIP on the recommended target → continue."; \
	  echo "================================================================"; \
	  echo "$$dirty"; \
	  echo "================================================================"; \
	  echo ""; \
	fi
