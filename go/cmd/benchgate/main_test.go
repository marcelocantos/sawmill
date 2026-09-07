// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

const sampleBase = `goos: darwin
goarch: arm64
pkg: github.com/marcelocantos/sawmill/perf
BenchmarkParse-16    10   1000000 ns/op   120.00 MB/s   50000 B/op   400 allocs/op   900.0 files
BenchmarkParse-16    10   1100000 ns/op   120.00 MB/s   50000 B/op   400 allocs/op   900.0 files
BenchmarkParse-16    10    900000 ns/op   120.00 MB/s   50000 B/op   400 allocs/op   900.0 files
BenchmarkFindReferences-16  100  20000000 ns/op  900000 B/op  9000 allocs/op   47.00 hits
PASS
`

func statuses(t *testing.T, base, got string, timing bool) map[string]string {
	t.Helper()
	b, err := parse(strings.NewReader(base))
	if err != nil {
		t.Fatal(err)
	}
	g, err := parse(strings.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range compare(b, g, timing, true) {
		out[v.name+" "+v.metric] = v.status
	}
	return out
}

func TestParseCollapsesRepeatsAndDropsProcSuffix(t *testing.T) {
	r, err := parse(strings.NewReader(sampleBase))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := r["BenchmarkParse"]
	if !ok {
		t.Fatalf("name not normalised: %v", r)
	}
	if got := median(m["ns/op"]); got != 1000000 {
		t.Fatalf("median ns/op = %v, want 1000000", got)
	}
}

// A benchmark's samples are reduced to their floor, not their middle:
// competing load only ever makes a run slower, so the fastest sample is
// the closest thing to an uncontended one. Allocation counts, which do
// not move with load, keep the median.
func TestDurationsReduceToTheirFloor(t *testing.T) {
	r, err := parse(strings.NewReader(sampleBase))
	if err != nil {
		t.Fatal(err)
	}
	if got := reduce("ns/op", r["BenchmarkParse"]["ns/op"]); got != 900000 {
		t.Fatalf("ns/op reduced to %v, want the minimum 900000", got)
	}
	if got := reduce("allocs/op", r["BenchmarkParse"]["allocs/op"]); got != 400 {
		t.Fatalf("allocs/op reduced to %v, want 400", got)
	}
	// One contended sample is not a regression while the floor holds.
	contended := strings.Replace(sampleBase, "1100000 ns/op", "9100000 ns/op", 1)
	if s := statuses(t, sampleBase, contended, true)["BenchmarkParse ns/op"]; s != "ok" {
		t.Fatalf("one contended sample: status %q", s)
	}
}

func TestAllocationsLockBothWays(t *testing.T) {
	// Allocations are a property of the code. A fifth more is a
	// regression; a fifth fewer is an improvement that must be re-locked
	// rather than quietly accepted.
	more := strings.ReplaceAll(sampleBase, "400 allocs/op", "500 allocs/op")
	if s := statuses(t, sampleBase, more, true)["BenchmarkParse allocs/op"]; s != "REGRESSION" {
		t.Fatalf("more allocations: status %q", s)
	}
	fewer := strings.ReplaceAll(sampleBase, "400 allocs/op", "300 allocs/op")
	if s := statuses(t, sampleBase, fewer, true)["BenchmarkParse allocs/op"]; s != "IMPROVED (re-lock)" {
		t.Fatalf("fewer allocations: status %q", s)
	}
}

// The corpus is the working tree, so its size moves under the gate. Those
// metrics are reported for context and never fail it.
func TestCorpusMetricsNeverFail(t *testing.T) {
	grown := strings.ReplaceAll(sampleBase, "900.0 files", "1200.0 files")
	st := statuses(t, sampleBase, grown, true)
	if st["BenchmarkParse files"] != "corpus" {
		t.Fatalf("files status = %q, want corpus", st["BenchmarkParse files"])
	}
	shrunk := strings.ReplaceAll(sampleBase, "47.00 hits", "3.00 hits")
	if s := statuses(t, sampleBase, shrunk, true)["BenchmarkFindReferences hits"]; s != "corpus" {
		t.Fatalf("hits status = %q, want corpus", s)
	}
}

func TestTimingHasToleranceAndCanBeSkipped(t *testing.T) {
	// A fresh run on a 12-core machine, 10% slower: within tolerance.
	slower := strings.ReplaceAll(strings.ReplaceAll(sampleBase, "-16", "-12"), "1000000 ns/op", "1100000 ns/op")
	if s := statuses(t, sampleBase, slower, true)["BenchmarkParse ns/op"]; s != "ok" {
		t.Fatalf("10%% slower: status %q", s)
	}
	much := strings.NewReplacer(
		"1000000 ns/op", "1000000000 ns/op",
		"1100000 ns/op", "1100000000 ns/op",
		"900000 ns/op", "900000000 ns/op",
	).Replace(sampleBase)
	if s := statuses(t, sampleBase, much, true)["BenchmarkParse ns/op"]; s != "REGRESSION" {
		t.Fatalf("1000x slower: status %q", s)
	}
	if s := statuses(t, much, sampleBase, true)["BenchmarkParse ns/op"]; s != "IMPROVED (re-lock)" {
		t.Fatalf("1000x faster: status %q", s)
	}
	if s := statuses(t, much, sampleBase, false)["BenchmarkParse ns/op"]; s != "skip" {
		t.Fatalf("timing off: status %q", s)
	}
}

// MB/s runs the other way round: more is better.
func TestThroughputDirectionIsInverted(t *testing.T) {
	faster := strings.ReplaceAll(sampleBase, "120.00 MB/s", "400.00 MB/s")
	if s := statuses(t, sampleBase, faster, true)["BenchmarkParse MB/s"]; s != "IMPROVED (re-lock)" {
		t.Fatalf("higher throughput: status %q", s)
	}
	if s := statuses(t, faster, sampleBase, true)["BenchmarkParse MB/s"]; s != "REGRESSION" {
		t.Fatalf("lower throughput: status %q", s)
	}
}

// -values=false is what CI runs: a different machine and a moving corpus
// can decide that every benchmark still exists and still runs, and nothing
// more.
func TestValuesOffSkipsEveryMetricButStillCatchesAMissingBenchmark(t *testing.T) {
	b, err := parse(strings.NewReader(sampleBase))
	if err != nil {
		t.Fatal(err)
	}
	slower := strings.ReplaceAll(sampleBase, "1000000 ns/op", "9000000 ns/op")
	g, err := parse(strings.NewReader(slower))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range compare(b, g, true, false) {
		if v.metric != "" && v.status != "skip" {
			t.Fatalf("%s %s: status %q, want skip", v.name, v.metric, v.status)
		}
	}
	onlyParse, err := parse(strings.NewReader(strings.SplitAfter(sampleBase, "900.0 files\n")[0]))
	if err != nil {
		t.Fatal(err)
	}
	var missing bool
	for _, v := range compare(b, onlyParse, true, false) {
		if v.name == "BenchmarkFindReferences" && v.status == "MISSING" {
			missing = true
		}
	}
	if !missing {
		t.Fatal("a dropped benchmark passed with -values=false")
	}
}

func TestMissingAndNewBenchmarks(t *testing.T) {
	onlyParse := strings.SplitAfter(sampleBase, "900.0 files\n")[0]
	st := statuses(t, sampleBase, onlyParse, true)
	if st["BenchmarkFindReferences "] != "MISSING" {
		t.Fatalf("dropped benchmark not reported: %v", st)
	}
	st = statuses(t, onlyParse, sampleBase, true)
	if st["BenchmarkFindReferences "] != "NEW" {
		t.Fatalf("added benchmark not reported: %v", st)
	}
}
