// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command benchgate compares a `go test -bench` run against a locked
// baseline and fails when any benchmark moved outside tolerance — in
// EITHER direction (🎯T165).
//
// A rise is a regression. A fall is a real improvement that the baseline
// no longer describes, and letting it through silently is how baselines
// drift until they guard nothing: the next regression only has to stay
// under the stale number. So an improvement fails too, with the
// instruction to re-lock (`make bench-lock`) in the same commit as the
// change that earned it.
//
// Metrics are compared by kind. Timing and bytes-per-op get a wide
// tolerance, and can be switched off (-timing=false) where the two files
// came from different machines, since ns/op recorded on one box says
// nothing about another. Allocation counts get a small one. Corpus-shape
// metrics — how many files a benchmark parsed, how many call sites a
// query found — are reported and never gated: sawmill's default corpus
// is its own working tree, so those numbers move whenever the repository
// does, and gating them would fail every commit that adds a file.
//
// Usage:
//
//	benchgate -base docs/perf/baseline.txt -new new.txt [-timing=false]
//
// Both files are raw `go test -bench` output. Repeated runs of a
// benchmark (-count=N) are collapsed to their median per metric first,
// and the GOMAXPROCS suffix is dropped from names so a baseline recorded
// on a 16-core box compares with a 12-core one.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Tolerances are fractions of the baseline value. Timing tolerance is
// deliberately wide: the reference baseline is recorded on a developer
// machine that is rarely idle, and a gate that fails on scheduler noise
// gets switched off, which is worse than a coarse one.
const (
	timingTolerance = 0.25
	allocTolerance  = 0.10
)

// corpusMetrics describe the corpus rather than the code, so they are
// printed for context and never fail the gate. A jump in one of them is
// how you find out that a timing "regression" is really a bigger corpus.
var corpusMetrics = map[string]bool{
	"files": true,
	"hits":  true,
}

// timingMetrics vary with the machine and its load.
var timingMetrics = map[string]bool{
	"ns/op": true,
	"B/op":  true,
	"MB/s":  true,
}

// benchLine matches one result line: name, iterations, then metric
// pairs. The name's -N suffix is GOMAXPROCS.
var benchLine = regexp.MustCompile(`^(Benchmark\S+?)(?:-\d+)?\s+(\d+)\s+(.*)$`)

// results maps benchmark name → metric → observed values.
type results map[string]map[string][]float64

// parse reads raw `go test -bench` output.
func parse(r io.Reader) (results, error) {
	out := results{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		m := benchLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		name := m[1]
		fields := strings.Fields(m[3])
		if len(fields)%2 != 0 {
			return nil, fmt.Errorf("odd metric list on %q", sc.Text())
		}
		if out[name] == nil {
			out[name] = map[string][]float64{}
		}
		for i := 0; i < len(fields); i += 2 {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				return nil, fmt.Errorf("%s: bad value %q: %w", name, fields[i], err)
			}
			unit := fields[i+1]
			out[name][unit] = append(out[name][unit], v)
		}
	}
	return out, sc.Err()
}

// median collapses repeated runs. For an even count it takes the lower
// middle, which keeps the value one that was actually observed.
func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[(len(s)-1)/2]
}

// reduce collapses one metric's repeated runs to the value the gate
// compares.
//
// A duration reduces to its MINIMUM, not its median. Competing load on
// the machine can only ever make a benchmark slower, so the fastest
// sample is the closest thing to an uncontended measurement, and the
// floor is what a same-machine comparison should be held to. The
// difference is not subtle: on this machine, with a large agent fan-out
// running, the mean of ten samples moved by up to 66% between runs
// while the floor moved by 5%. MB/s reduces to its MAXIMUM for the same
// reason, since it runs the other way round. Everything else — bytes
// and allocations per op, corpus shape — does not vary with load and
// keeps the median.
func reduce(metric string, xs []float64) float64 {
	switch metric {
	case "ns/op":
		return slices.Min(xs)
	case "MB/s":
		return slices.Max(xs)
	default:
		return median(xs)
	}
}

// verdict is one row of the comparison.
type verdict struct {
	name, metric string
	base, got    float64
	delta        float64 // fraction of base; NaN-free (base 0 handled)
	status       string  // "ok", "REGRESSION", "IMPROVED (re-lock)", "NEW", "MISSING", "skip", "corpus"
}

// compare produces one verdict per (benchmark, metric) in the union of
// both files.
func compare(base, got results, timing, values bool) []verdict {
	var out []verdict
	names := map[string]bool{}
	for n := range base {
		names[n] = true
	}
	for n := range got {
		names[n] = true
	}
	var sorted []string
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	for _, name := range sorted {
		b, g := base[name], got[name]
		if b == nil {
			out = append(out, verdict{name: name, status: "NEW"})
			continue
		}
		if g == nil {
			out = append(out, verdict{name: name, status: "MISSING"})
			continue
		}
		var metrics []string
		for m := range b {
			metrics = append(metrics, m)
		}
		sort.Strings(metrics)
		for _, metric := range metrics {
			gv, ok := g[metric]
			if !ok {
				out = append(out, verdict{name: name, metric: metric, base: reduce(metric, b[metric]), status: "MISSING"})
				continue
			}
			v := verdict{name: name, metric: metric, base: reduce(metric, b[metric]), got: reduce(metric, gv)}
			if v.base != 0 {
				v.delta = (v.got - v.base) / v.base
			} else if v.got != 0 {
				v.delta = 1
			}
			var tol float64
			switch {
			case !values:
				v.status = "skip"
				out = append(out, v)
				continue
			case corpusMetrics[metric]:
				v.status = "corpus"
				out = append(out, v)
				continue
			case timingMetrics[metric]:
				if !timing {
					v.status = "skip"
					out = append(out, v)
					continue
				}
				tol = timingTolerance
			default: // allocs/op and anything unknown
				tol = allocTolerance
			}
			// MB/s runs the other way: more is better.
			delta := v.delta
			if metric == "MB/s" {
				delta = -delta
			}
			switch {
			case delta > tol:
				v.status = "REGRESSION"
			case delta < -tol:
				v.status = "IMPROVED (re-lock)"
			default:
				v.status = "ok"
			}
			out = append(out, v)
		}
	}
	return out
}

func main() {
	basePath := flag.String("base", "docs/perf/baseline.txt", "locked baseline (raw go test -bench output)")
	newPath := flag.String("new", "", "fresh run to compare (raw go test -bench output)")
	timing := flag.Bool("timing", true, "compare ns/op, B/op and MB/s; disable across machines")
	values := flag.Bool("values", true, "compare metric values at all; with -values=false the gate only "+
		"checks that every benchmark in the baseline still exists and still runs, which is all a run on "+
		"another machine, or against a different corpus, can honestly decide")
	flag.Parse()
	if *newPath == "" {
		fmt.Fprintln(os.Stderr, "benchgate: -new is required")
		os.Exit(2)
	}
	base, err := readResults(*basePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchgate:", err)
		os.Exit(2)
	}
	got, err := readResults(*newPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchgate:", err)
		os.Exit(2)
	}
	if len(got) == 0 {
		fmt.Fprintln(os.Stderr, "benchgate: no benchmark lines in", *newPath)
		os.Exit(2)
	}

	verdicts := compare(base, got, *timing, *values)
	failed := 0
	w := os.Stdout
	fmt.Fprintf(w, "%-52s %-14s %14s %14s %8s  %s\n", "benchmark", "metric", "baseline", "now", "delta", "status")
	for _, v := range verdicts {
		switch v.status {
		case "REGRESSION", "IMPROVED (re-lock)", "MISSING":
			failed++
		}
		if v.metric == "" {
			fmt.Fprintf(w, "%-52s %-14s %14s %14s %8s  %s\n", v.name, "", "", "", "", v.status)
			continue
		}
		fmt.Fprintf(w, "%-52s %-14s %14.6g %14.6g %+7.1f%%  %s\n",
			v.name, v.metric, v.base, v.got, v.delta*100, v.status)
	}
	if failed > 0 {
		fmt.Fprintf(w, "\nbenchgate: %d metric(s) outside tolerance. A REGRESSION needs a fix; an IMPROVED "+
			"result needs the baseline re-locked in the same commit (make bench-lock).\n", failed)
		os.Exit(1)
	}
	fmt.Fprintln(w, "\nbenchgate: within tolerance")
}

func readResults(path string) (results, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parse(f)
}
