// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

// Index-build benchmarks live in the model package (not perf) because the
// build step model.Load runs, incrementalParse, is internal. They share the
// perf package's corpus so all numbers describe the same repository.

import (
	"path/filepath"
	"testing"

	"github.com/marcelocantos/sawmill/perf"
	"github.com/marcelocantos/sawmill/scope"
	"github.com/marcelocantos/sawmill/store"
)

// benchCorpus resolves the corpus and its scope classifier, or skips.
func benchCorpus(b *testing.B) (string, *scope.Classifier) {
	b.Helper()
	root, err := perf.CorpusRoot()
	if err != nil {
		b.Skip(err)
	}
	classifier, err := scope.New(root)
	if err != nil {
		b.Fatalf("scope.New: %v", err)
	}
	return root, classifier
}

// openBenchStore opens a fresh on-disk store — the same storage model.Load
// uses — in a temporary directory.
func openBenchStore(b *testing.B) *store.Store {
	b.Helper()
	s, err := store.Open(filepath.Join(b.TempDir(), "store.db"))
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	return s
}

// BenchmarkIndexBuildCold measures a first-ever load of the corpus: walk,
// hash, parse, extract symbols and edges, and write everything to a fresh
// on-disk store. This is the cost of the first parse call on a new project.
func BenchmarkIndexBuildCold(b *testing.B) {
	root, classifier := benchCorpus(b)
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s := openBenchStore(b)
		b.StartTimer()

		if err := incrementalParse(root, s, classifier); err != nil {
			b.Fatalf("incrementalParse: %v", err)
		}

		b.StopTimer()
		if i == 0 {
			n, err := s.FileCount()
			if err != nil {
				b.Fatalf("CountFiles: %v", err)
			}
			b.ReportMetric(float64(n), "files")
		}
		s.Close()
		b.StartTimer()
	}
}

// BenchmarkIndexBuildWarm measures the load of an already-indexed, unchanged
// corpus: the walk plus the per-file change check. This is the cost every
// daemon restart pays before a project is usable.
func BenchmarkIndexBuildWarm(b *testing.B) {
	root, classifier := benchCorpus(b)
	s := openBenchStore(b)
	defer s.Close()
	if err := incrementalParse(root, s, classifier); err != nil {
		b.Fatalf("initial incrementalParse: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := incrementalParse(root, s, classifier); err != nil {
			b.Fatalf("incrementalParse: %v", err)
		}
	}
}

// BenchmarkRecomputeImportance measures the PageRank pass over the symbol
// graph. Load runs it once after the walk, and the manager runs it again
// after every single file change, so it bounds how quickly an edit becomes
// visible.
func BenchmarkRecomputeImportance(b *testing.B) {
	root, classifier := benchCorpus(b)
	s := openBenchStore(b)
	defer s.Close()
	if err := incrementalParse(root, s, classifier); err != nil {
		b.Fatalf("incrementalParse: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.RecomputeImportance(); err != nil {
			b.Fatalf("RecomputeImportance: %v", err)
		}
	}
}
