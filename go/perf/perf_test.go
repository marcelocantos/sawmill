// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package perf_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/gitindex"
	"github.com/marcelocantos/sawmill/gitrepo"
	"github.com/marcelocantos/sawmill/mcp"
	"github.com/marcelocantos/sawmill/model"
	"github.com/marcelocantos/sawmill/perf"
	"github.com/marcelocantos/sawmill/scope"
)

// SymbolEnv overrides the symbol that find_references and rename target.
// The default is the corpus's most central function, so the benchmark
// exercises the many-call-site case rather than a miss.
const SymbolEnv = "SAWMILL_BENCH_SYMBOL"

// gitIndexWait bounds how long loadShipped waits for the model's background
// HEAD index. The wait keeps that work out of the timed region.
const gitIndexWait = 5 * time.Minute

// gitIndexPoll is the interval at which loadShipped checks the git index.
const gitIndexPoll = 50 * time.Millisecond

// corpus resolves the benchmark corpus or skips the benchmark.
func corpus(b *testing.B) string {
	b.Helper()
	root, err := perf.CorpusRoot()
	if err != nil {
		b.Skip(err)
	}
	return root
}

// corpusSource is one parseable file of the corpus, read once in setup.
type corpusSource struct {
	path    string
	adapter adapters.LanguageAdapter
	source  []byte
}

// readCorpus walks root exactly as model.Load does — same scope classifier,
// same adapter lookup, same parse guard — and returns the files that the
// index would parse.
func readCorpus(b *testing.B, root string) []corpusSource {
	b.Helper()
	classifier, err := scope.New(root)
	if err != nil {
		b.Fatalf("scope.New: %v", err)
	}
	var files []corpusSource
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != root && classifier.ShouldSkipDir(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if classifier.Classify(path, false) == scope.Ignored {
			return nil
		}
		adapter := adapters.ForExtension(strings.TrimPrefix(filepath.Ext(path), "."))
		if adapter == nil {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !forest.ShouldParse(source) {
			return nil
		}
		files = append(files, corpusSource{path: path, adapter: adapter, source: source})
		return nil
	})
	if err != nil {
		b.Fatalf("walking %s: %v", root, err)
	}
	if len(files) == 0 {
		b.Fatalf("corpus %s has no parseable files", root)
	}
	return files
}

// BenchmarkParse measures raw Tree-sitter parsing over every file the index
// would parse: no store, no symbol extraction. ns/op is one full pass over
// the corpus; MB/s is the parser's throughput on that corpus.
func BenchmarkParse(b *testing.B) {
	root := corpus(b)
	files := readCorpus(b, root)
	var total int64
	for _, f := range files {
		total += int64(len(f.source))
	}
	b.SetBytes(total)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, f := range files {
			tree, err := forest.ParseSource(f.source, f.adapter)
			if err != nil {
				b.Fatalf("parsing %s: %v", f.path, err)
			}
			tree.Release()
		}
	}
	// ReportMetric after the loop: ResetTimer discards metrics reported
	// before it.
	b.ReportMetric(float64(len(files)), "files")
}

// BenchmarkGitIndexHead measures indexing HEAD of the corpus into a fresh
// on-disk gitindex store, which is what model.Load kicks off in the
// background on every first load of a project. Each iteration starts from an
// empty store so blob dedup cannot short-circuit the work.
func BenchmarkGitIndexHead(b *testing.B) {
	root := corpus(b)
	repo, err := gitrepo.Open(root)
	if err != nil {
		b.Fatalf("gitrepo.Open: %v", err)
	}
	head, err := repo.Head()
	if err != nil {
		b.Fatalf("repo.Head: %v", err)
	}
	entries, err := repo.FilesAtCommit(head)
	if err != nil {
		b.Fatalf("FilesAtCommit: %v", err)
	}
	b.ReportMetric(float64(len(entries)), "files")

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := b.TempDir()
		s, err := gitindex.Open(filepath.Join(dir, "gitindex.db"))
		if err != nil {
			b.Fatalf("gitindex.Open: %v", err)
		}
		ix := gitindex.NewIndexer(s, repo)
		b.StartTimer()

		if err := ix.EnsureCommitIndexed(head); err != nil {
			b.Fatalf("EnsureCommitIndexed: %v", err)
		}

		b.StopTimer()
		if err := ix.Close(); err != nil {
			b.Fatalf("closing index: %v", err)
		}
		b.StartTimer()
	}
}

// loadShipped loads the corpus through model.Load — the daemon's path: an
// on-disk SQLite store, the tree cache and the watcher — with HOME pointed
// at a temporary directory so nothing lands in ~/.sawmill. It waits for the
// background HEAD index to finish so that work is not running during the
// timed region.
func loadShipped(b *testing.B, root string) *model.CodebaseModel {
	b.Helper()
	b.Setenv("HOME", b.TempDir())
	m, err := model.Load(root)
	if err != nil {
		b.Fatalf("model.Load: %v", err)
	}
	b.Cleanup(func() { m.Close() })

	if m.GitIndex == nil {
		return m
	}
	head, err := m.GitIndex.Repo().Head()
	if err != nil {
		b.Fatalf("repo.Head: %v", err)
	}
	deadline := time.Now().Add(gitIndexWait)
	for {
		indexed, err := m.GitIndex.Store().IsCommitIndexed(head)
		if err != nil {
			b.Fatalf("IsCommitIndexed: %v", err)
		}
		if indexed {
			return m
		}
		if time.Now().After(deadline) {
			b.Fatalf("git index of HEAD did not finish within %v", gitIndexWait)
		}
		time.Sleep(gitIndexPoll)
	}
}

// benchSymbol picks the symbol the handler benchmarks target: SymbolEnv, or
// the corpus's most central function.
func benchSymbol(b *testing.B, m *model.CodebaseModel) string {
	b.Helper()
	if env := os.Getenv(SymbolEnv); env != "" {
		return env
	}
	central, err := m.CentralSymbols("", "function", 1)
	if err != nil {
		b.Fatalf("CentralSymbols: %v", err)
	}
	if len(central) == 0 {
		b.Fatal("corpus has no central function; set " + SymbolEnv)
	}
	return central[0].Name
}

// call runs one MCP tool through the handler and fails on a tool-level error.
func call(b *testing.B, h *mcp.Handler, tool string, args map[string]any) string {
	b.Helper()
	text, isErr, err := h.Call(tool, args)
	if err != nil {
		b.Fatalf("%s: %v", tool, err)
	}
	if isErr {
		b.Fatalf("%s: %s", tool, text)
	}
	return text
}

// BenchmarkFindReferences measures the find_references tool on a loaded
// model: a reverse-edge query over the symbol graph plus a per-hit scope
// lookup. The "hits" metric is the number of call sites reported.
func BenchmarkFindReferences(b *testing.B) {
	root := corpus(b)
	m := loadShipped(b, root)
	h := mcp.NewHandlerWithModel(m, nil)
	defer h.Close()
	symbol := benchSymbol(b, m)
	args := map[string]any{"symbol": symbol}

	out := call(b, h, "find_references", args)
	var hits int
	fmt.Sscanf(out, "%d call site(s)", &hits)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		call(b, h, "find_references", args)
	}
	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkRename measures a whole-corpus rename preview: every tracked file
// is loaded from the store, parsed (or served from the tree cache), scope
// analysed and rewritten. Nothing is applied. The "files" metric is the
// number of files the rename touched.
func BenchmarkRename(b *testing.B) {
	root := corpus(b)
	m := loadShipped(b, root)
	h := mcp.NewHandlerWithModel(m, nil)
	defer h.Close()
	symbol := benchSymbol(b, m)
	args := map[string]any{"from": symbol, "to": symbol + "Renamed"}

	out := call(b, h, "rename", args)
	var touched int
	fmt.Sscanf(strings.TrimPrefix(out, fmt.Sprintf("Renamed %q → %q in ", symbol, symbol+"Renamed")), "%d file(s)", &touched)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		call(b, h, "rename", args)
	}
	b.ReportMetric(float64(touched), "files")
}
