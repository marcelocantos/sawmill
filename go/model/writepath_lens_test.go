//go:build writepathlens && darwin && arm64

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Write-path lens harness. Not part of make test: every file in this
// measurement is built with -tags writepathlens.
//
// It drives the real index functions (incrementalParse, parseAndIndexFile,
// Store.RecomputeImportance, gitindex.IndexHead) against a temporary store.
// It does not call model.Load, which would create a store under the user's
// sawmill directory, and it does not start the daemon.
//
//	cd go && go test -tags writepathlens -count=1 -timeout 30m -v -run '^TestWritePathLens$' ./model
package model

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/marcelocantos/sawmill/adapters"
	"github.com/marcelocantos/sawmill/forest"
	"github.com/marcelocantos/sawmill/gitindex"
	"github.com/marcelocantos/sawmill/gitrepo"
	"github.com/marcelocantos/sawmill/index"
	"github.com/marcelocantos/sawmill/scope"
	"github.com/marcelocantos/sawmill/store"
	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// writePathFiles is the corpus. Growth per 1,000 files is this run, not a scale-up.
const writePathFiles = 1000

const writePathRuns = 3

// writePathSummary is the one summary row measured with the summary stage
// enabled alone. The shipped indexer does not write it unless
// SAWMILL_SUMMARISE=1, and this harness never sets that.
const writePathSummary = "Fn returns its argument plus a constant and prints the argument."

type writeCounts struct {
	Logical     uint64 `json:"ri_logical_writes"`
	Physical    uint64 `json:"ri_diskio_byteswritten"`
	Commits     uint64 `json:"commits"`
	Frames      uint64 `json:"wal_frames"`
	Checkpoints uint64 `json:"checkpoints"`
	Payload     int64  `json:"payload_bytes,omitempty"`
	MS          int64  `json:"ms"`
}

type pragmaInfo struct {
	PageSize       int    `json:"page_size"`
	Synchronous    int    `json:"synchronous"`
	JournalMode    string `json:"journal_mode"`
	AutoCheckpoint int    `json:"wal_autocheckpoint"`
}

type writePathRun struct {
	Schema            writeCounts            `json:"schema"`
	Cold              writeCounts            `json:"cold"`
	Stages            map[string]writeCounts `json:"stages"`
	StageSum          writeCounts            `json:"stage_sum"`
	Reindex           writeCounts            `json:"reindex"`
	ImportanceAgain   writeCounts            `json:"importance_again"`
	Summary           writeCounts            `json:"summary"`
	Git               writeCounts            `json:"git"`
	StoreBytesSchema  int64                  `json:"store_bytes_after_schema"`
	StoreBytesCold    int64                  `json:"store_bytes_after_cold"`
	StoreBytesReindex int64                  `json:"store_bytes_after_reindex"`
	GitIndexBytes     int64                  `json:"gitindex_bytes"`
	Symbols           int64                  `json:"symbols"`
	Refs              int64                  `json:"refs"`
	Nodes             int64                  `json:"nodes"`
	Files             int64                  `json:"files"`
	DustStore         string                 `json:"dust_store"`
	DustGitIndex      string                 `json:"dust_gitindex"`
	ExplainImportance string                 `json:"explain_importance"`
	ExplainFTS        string                 `json:"explain_fts"`
}

type writePathReport struct {
	CorpusFiles    int            `json:"corpus_files"`
	CorpusBytes    int64          `json:"corpus_bytes"`
	Runs           []writePathRun `json:"runs"`
	PageSize       int            `json:"page_size"`
	Synchronous    int            `json:"synchronous"`
	JournalMode    string         `json:"journal_mode"`
	AutoCheckpoint int            `json:"wal_autocheckpoint"`
	SummariseEnv   string         `json:"sawmill_summarise"`
	EmbedEnv       string         `json:"sawmill_embed_model"`
	SummaryBytes   int            `json:"summary_bytes"`
	Hook           string         `json:"wal_hook"`
}

func TestWritePathLens(t *testing.T) {
	logical, physical, err := readDiskWrites()
	if err != nil {
		t.Fatalf("proc_pid_rusage: %v", err)
	}
	t.Logf("rusage baseline logical=%d physical=%d", logical, physical)

	report := writePathReport{
		CorpusFiles:  writePathFiles,
		SummariseEnv: os.Getenv("SAWMILL_SUMMARISE"),
		EmbedEnv:     os.Getenv("SAWMILL_EMBED_MODEL"),
		SummaryBytes: len(writePathSummary),
		Hook:         "wal hook counts frames and checkpoints at the connection's wal_autocheckpoint threshold, same as sqlite's default hook",
	}

	for run := 1; run <= writePathRuns; run++ {
		fmt.Printf("WRITEPATH run %d starting\n", run)
		one, corpusBytes, err := measureWritePathRun(t, run)
		if err != nil {
			t.Fatal(err)
		}
		report.CorpusBytes = corpusBytes
		report.PageSize = one.page.PageSize
		report.Synchronous = one.page.Synchronous
		report.JournalMode = one.page.JournalMode
		report.AutoCheckpoint = one.page.AutoCheckpoint
		report.Runs = append(report.Runs, one.run)
		fmt.Printf("WRITEPATH run %d cold logical=%d physical=%d commits=%d frames=%d checkpoints=%d store=%d git_logical=%d git_frames=%d\n",
			run,
			one.run.Cold.Logical, one.run.Cold.Physical, one.run.Cold.Commits, one.run.Cold.Frames, one.run.Cold.Checkpoints,
			one.run.StoreBytesCold-one.run.StoreBytesSchema,
			one.run.Git.Logical, one.run.Git.Frames)
	}

	buf, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("WRITEPATH_JSON %s\n", buf)
}

type measuredRun struct {
	run  writePathRun
	page pragmaInfo
}

func measureWritePathRun(t *testing.T, run int) (measuredRun, int64, error) {
	t.Helper()
	root := t.TempDir()
	corpus := filepath.Join(root, "corpus")
	if err := os.Mkdir(corpus, 0o755); err != nil {
		return measuredRun{}, 0, err
	}
	paths, corpusBytes, err := writeCorpus(corpus)
	if err != nil {
		return measuredRun{}, 0, err
	}
	if err := commitCorpus(corpus); err != nil {
		return measuredRun{}, 0, err
	}

	storePath := filepath.Join(root, "store", "store.db")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o755); err != nil {
		return measuredRun{}, 0, err
	}

	var out measuredRun
	s, db, schema, info, err := openMeasuredStore(storePath)
	if err != nil {
		return measuredRun{}, 0, fmt.Errorf("run %d open store: %w", run, err)
	}
	out.page = info
	out.run.Schema = schema
	out.run.StoreBytesSchema = sqliteBytes(storePath)

	cold, err := measureCounts(func() error {
		classifier, err := scope.New(corpus)
		if err != nil {
			return err
		}
		m := &CodebaseModel{Root: corpus, Store: s, Scope: classifier}
		if warnings, err := m.refreshIndex(true); err != nil || len(warnings) != 0 {
			return fmt.Errorf("initial index: %v, warnings %v", err, warnings)
		}
		return s.RecomputeImportance()
	})
	if err != nil {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d cold: %w", run, err)
	}
	out.run.Cold = cold
	out.run.StoreBytesCold = sqliteBytes(storePath)

	files, err := scalar(db, "SELECT COUNT(*) FROM files")
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	symbols, err := scalar(db, "SELECT COUNT(*) FROM symbols")
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	refs, err := scalar(db, "SELECT COUNT(*) FROM symbol_refs")
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	if files != writePathFiles {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d indexed %d files, want %d", run, files, writePathFiles)
	}
	out.run.Files = files
	out.run.Symbols = symbols
	out.run.Refs = refs

	out.run.ExplainImportance, err = explainPlan(db, "SELECT name FROM symbols WHERE importance > 0 ORDER BY importance DESC LIMIT 5")
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	out.run.ExplainFTS, err = explainPlan(db, "SELECT rowid FROM symbols_fts WHERE symbols_fts MATCH 'Fn' LIMIT 5")
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}

	reindexPath := paths[0]
	body, err := os.ReadFile(reindexPath)
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	if err := os.WriteFile(reindexPath, append(body, []byte("\n// reindex\n")...), 0o644); err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	reindex, err := measureCounts(func() error {
		classifier, err := scope.New(corpus)
		if err != nil {
			return err
		}
		m := &CodebaseModel{Root: corpus, Store: s, Scope: classifier}
		m.parseAndIndexFile(reindexPath)
		return nil
	})
	if err != nil {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d reindex: %w", run, err)
	}
	got, err := s.ReadSource(reindexPath)
	if err != nil {
		s.Close()
		return measuredRun{}, 0, err
	}
	if len(got) == len(body) {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d reindex left the stored source unchanged", run)
	}
	out.run.Reindex = reindex
	out.run.StoreBytesReindex = sqliteBytes(storePath)

	again, err := measureCounts(func() error { return s.RecomputeImportance() })
	if err != nil {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d importance again: %w", run, err)
	}
	out.run.ImportanceAgain = again

	summary, err := measureCounts(func() error {
		// SymbolsInFile does not scan the row id.
		var symbolID int64
		if err := db.QueryRow("SELECT id FROM symbols WHERE file_path = ? ORDER BY id LIMIT 1", reindexPath).Scan(&symbolID); err != nil {
			return err
		}
		return s.UpsertSummary(store.SummaryRecord{
			SymbolID:    symbolID,
			Summary:     writePathSummary,
			PromptID:    "writepath-lens",
			ModelID:     "none",
			GeneratedAt: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		}, []store.KGEdgeRecord{{
			SrcSymbolID: symbolID,
			DstName:     "Fn",
			Kind:        "calls",
			Confidence:  1,
			PromptID:    "writepath-lens",
		}})
	})
	if err != nil {
		s.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d summary: %w", run, err)
	}
	summary.Payload = int64(len(writePathSummary) + len("Fn") + len("calls"))
	out.run.Summary = summary

	if err := s.Close(); err != nil {
		return measuredRun{}, 0, err
	}

	stageStore := filepath.Join(root, "stages", "store.db")
	if err := os.MkdirAll(filepath.Dir(stageStore), 0o755); err != nil {
		return measuredRun{}, 0, err
	}
	stages, sum, err := measureStages(stageStore, paths)
	if err != nil {
		return measuredRun{}, 0, fmt.Errorf("run %d stages: %w", run, err)
	}
	out.run.Stages = stages
	out.run.StageSum = sum
	out.run.Cold.Payload = sum.Payload

	gitPath := filepath.Join(root, "gitindex", "gitindex.db")
	if err := os.MkdirAll(filepath.Dir(gitPath), 0o755); err != nil {
		return measuredRun{}, 0, err
	}
	gi, _, _, _, err := openMeasuredGit(gitPath)
	if err != nil {
		return measuredRun{}, 0, fmt.Errorf("run %d git open: %w", run, err)
	}
	repo, err := gitrepo.Open(corpus)
	if err != nil {
		gi.Close()
		return measuredRun{}, 0, err
	}
	ix := gitindex.NewIndexer(gi, repo)
	gitCounts, err := measureCounts(func() error { return ix.IndexHead() })
	if err != nil {
		gi.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d git index: %w", run, err)
	}
	gitCounts.Payload = corpusBytes
	nodes, err := scalar(mustDB(t, gi), "SELECT COUNT(*) FROM nodes")
	if err != nil {
		gi.Close()
		return measuredRun{}, 0, err
	}
	out.run.Nodes = nodes
	out.run.Git = gitCounts
	out.run.GitIndexBytes = sqliteBytes(gitPath)
	if nodes == 0 {
		gi.Close()
		return measuredRun{}, 0, fmt.Errorf("run %d git index stored no nodes", run)
	}
	gi.Close()

	out.run.DustStore = dust(filepath.Dir(storePath))
	out.run.DustGitIndex = dust(filepath.Dir(gitPath))
	return out, corpusBytes, nil
}

func writeCorpus(dir string) ([]string, int64, error) {
	paths := make([]string, writePathFiles)
	var total int64
	for i := 0; i < writePathFiles; i++ {
		name := fmt.Sprintf("f%04d.go", i)
		body := corpusFile(i)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return nil, 0, err
		}
		paths[i] = path
		total += int64(len(body))
	}
	return paths, total, nil
}

func corpusFile(i int) []byte {
	return fmt.Appendf(nil, `package corpus

import "fmt"

// T%[1]d is a value holder.
type T%[1]d struct {
	N int
}

// Fn%[1]d returns n plus %[1]d.
func Fn%[1]d(n int) int {
	fmt.Println(n)
	return n + %[1]d
}

// G%[1]d calls Fn%[1]d.
func G%[1]d(n int) int {
	return Fn%[1]d(n)
}
`, i)
}

func commitCorpus(dir string) error {
	r, err := git.PlainInit(dir, false)
	if err != nil {
		return err
	}
	w, err := r.Worktree()
	if err != nil {
		return err
	}
	for i := 0; i < writePathFiles; i++ {
		if _, err := w.Add(fmt.Sprintf("f%04d.go", i)); err != nil {
			return err
		}
	}
	_, err = w.Commit("corpus", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Lens",
			Email: "lens@example.com",
			When:  time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		},
	})
	return err
}

func openMeasuredStore(path string) (*store.Store, *sql.DB, writeCounts, pragmaInfo, error) {
	var s *store.Store
	var db *sql.DB
	var info pragmaInfo
	counts, err := measureCounts(func() error {
		var err error
		s, err = store.Open(path)
		if err != nil {
			return err
		}
		db, err = sqliteDB(s)
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		info, err = installWriteHooks(db)
		return err
	})
	if err != nil && s != nil {
		s.Close()
	}
	return s, db, counts, info, err
}

func openMeasuredGit(path string) (*gitindex.Store, *sql.DB, writeCounts, pragmaInfo, error) {
	var s *gitindex.Store
	var db *sql.DB
	var info pragmaInfo
	counts, err := measureCounts(func() error {
		var err error
		s, err = gitindex.Open(path)
		if err != nil {
			return err
		}
		db, err = sqliteDB(s)
		if err != nil {
			return err
		}
		info, err = installWriteHooks(db)
		return err
	})
	if err != nil && s != nil {
		s.Close()
	}
	return s, db, counts, info, err
}

func measureStages(path string, files []string) (map[string]writeCounts, writeCounts, error) {
	s, _, _, _, err := openMeasuredStore(path)
	if err != nil {
		return nil, writeCounts{}, err
	}
	defer s.Close()

	stages := map[string]writeCounts{
		"files":      {},
		"symbols":    {},
		"references": {},
	}
	var sum writeCounts
	for i, path := range files {
		source, err := os.ReadFile(path)
		if err != nil {
			return nil, writeCounts{}, err
		}
		ext := "go"
		adapter := adapters.ForExtension(ext)
		if adapter == nil {
			return nil, writeCounts{}, fmt.Errorf("no adapter for %s", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, writeCounts{}, err
		}
		if !forest.ShouldParse(source) {
			return nil, writeCounts{}, fmt.Errorf("ShouldParse rejected %s", path)
		}
		tree, err := forest.ParseSource(source, adapter)
		if err != nil || tree == nil {
			return nil, writeCounts{}, fmt.Errorf("parse %s: %w", path, err)
		}
		symbols := index.ExtractSymbolsFromPartsMode(source, tree, adapter, path, index.FullMode)
		edges := index.ExtractEdgesFromParts(source, tree, adapter, index.FullMode)
		tree.Close()
		records := symbolsToRecords(symbols, path, source)
		refRecords := edgesToRecords(edges)

		filePayload := int64(len(source))
		var symPayload int64
		for _, rec := range records {
			symPayload += int64(len(rec.Name) + len(rec.Kind) + len(rec.Signature) + len(rec.Doc) + len(rec.Evidence))
		}
		var refPayload int64
		for _, e := range edges {
			refPayload += int64(len(e.DstName) + len(string(e.Kind)))
		}

		fileCounts, err := measureCounts(func() error {
			return s.UpsertFile(path, ext, info.ModTime(), hashBytes(source), source, "owned")
		})
		if err != nil {
			return nil, writeCounts{}, err
		}
		fileCounts.Payload = filePayload
		symCounts, err := measureCounts(func() error { return s.UpdateSymbols(path, records) })
		if err != nil {
			return nil, writeCounts{}, err
		}
		symCounts.Payload = symPayload
		refCounts, err := measureCounts(func() error { return s.UpdateRefs(path, refRecords) })
		if err != nil {
			return nil, writeCounts{}, err
		}
		refCounts.Payload = refPayload
		filesStage := stages["files"]
		symbolsStage := stages["symbols"]
		refsStage := stages["references"]
		addCounts(&filesStage, fileCounts)
		addCounts(&symbolsStage, symCounts)
		addCounts(&refsStage, refCounts)
		stages["files"] = filesStage
		stages["symbols"] = symbolsStage
		stages["references"] = refsStage
		if i > 0 && i%250 == 0 {
			fmt.Printf("WRITEPATH staged %d/%d\n", i, len(files))
		}
	}
	imp, err := measureCounts(func() error { return s.RecomputeImportance() })
	if err != nil {
		return nil, writeCounts{}, err
	}
	stages["importance"] = imp
	stages["summaries"] = writeCounts{}
	for _, c := range stages {
		addCounts(&sum, c)
	}
	return stages, sum, nil
}

func addCounts(dst *writeCounts, src writeCounts) {
	dst.Logical += src.Logical
	dst.Physical += src.Physical
	dst.Commits += src.Commits
	dst.Frames += src.Frames
	dst.Checkpoints += src.Checkpoints
	dst.Payload += src.Payload
	dst.MS += src.MS
}

type writeSnap struct {
	logical, physical uint64
	commits, frames   uint64
	checkpoints       uint64
}

func takeSnap() (writeSnap, error) {
	logical, physical, err := readDiskWrites()
	if err != nil {
		return writeSnap{}, err
	}
	writePathMu.Lock()
	frames := writePathFrames
	checkpoints := writePathCheckpoints
	writePathMu.Unlock()
	return writeSnap{
		logical:     logical,
		physical:    physical,
		commits:     writePathCommits.Load(),
		frames:      frames,
		checkpoints: checkpoints,
	}, nil
}

func measureCounts(fn func() error) (writeCounts, error) {
	before, err := takeSnap()
	if err != nil {
		return writeCounts{}, err
	}
	start := time.Now()
	if err := fn(); err != nil {
		return writeCounts{}, err
	}
	after, err := takeSnap()
	if err != nil {
		return writeCounts{}, err
	}
	return writeCounts{
		Logical:     after.logical - before.logical,
		Physical:    after.physical - before.physical,
		Commits:     after.commits - before.commits,
		Frames:      after.frames - before.frames,
		Checkpoints: after.checkpoints - before.checkpoints,
		MS:          time.Since(start).Milliseconds(),
	}, nil
}

func sqliteBytes(path string) int64 {
	var n int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err == nil {
			n += info.Size()
		}
	}
	return n
}

func scalar(db *sql.DB, query string) (int64, error) {
	var n int64
	err := db.QueryRow(query).Scan(&n)
	return n, err
}

func explainPlan(db *sql.DB, query string) (string, error) {
	rows, err := db.Query("EXPLAIN QUERY PLAN " + query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	var b []byte
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		if len(b) > 0 {
			b = append(b, " | "...)
		}
		b = fmt.Appendf(b, "%v", vals[len(vals)-1])
	}
	return string(b), rows.Err()
}

func sqliteDB(storeAny any) (*sql.DB, error) {
	v := reflect.ValueOf(storeAny)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return nil, fmt.Errorf("nil store %T", storeAny)
	}
	f := v.Elem().FieldByName("db")
	if !f.IsValid() {
		return nil, fmt.Errorf("no db field on %T", storeAny)
	}
	return *(**sql.DB)(unsafe.Pointer(f.UnsafeAddr())), nil
}

func mustDB(t *testing.T, storeAny any) *sql.DB {
	t.Helper()
	db, err := sqliteDB(storeAny)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func dust(dir string) string {
	out, err := exec.Command("dust", "-d", "1", "-x", dir).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("dust: %v\n%s", err, out)
	}
	return string(out)
}

var (
	writePathMu          sync.Mutex
	writePathFrames      uint64
	writePathCheckpoints uint64
	writePathLast        = map[uintptr]int32{}
	writePathCommits     atomic.Uint64
)

// walHook is installed in place of sqlite's default autocheckpoint hook.
// Registering any wal hook replaces that default, so this one counts frames
// and then checkpoints at the same threshold the connection already had.
func walHook(tls *libc.TLS, clientData uintptr, db uintptr, zDb uintptr, nFrame int32) int32 {
	threshold := int32(clientData)
	writePathMu.Lock()
	prev := writePathLast[db]
	delta := nFrame - prev
	if delta < 0 {
		delta = nFrame
	}
	writePathFrames += uint64(delta)
	writePathLast[db] = nFrame
	writePathMu.Unlock()
	if threshold > 0 && nFrame >= threshold {
		sqlite3.Xsqlite3_wal_checkpoint(tls, db, zDb)
		writePathMu.Lock()
		writePathCheckpoints++
		writePathLast[db] = 0
		writePathMu.Unlock()
	}
	return 0
}

func cFuncPtr[T any](f T) uintptr {
	return *(*uintptr)(unsafe.Pointer(&struct{ f T }{f}))
}

func installWriteHooks(db *sql.DB) (pragmaInfo, error) {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return pragmaInfo{}, err
	}
	defer c.Close()

	var info pragmaInfo
	if err := c.QueryRowContext(ctx, "PRAGMA page_size").Scan(&info.PageSize); err != nil {
		return info, err
	}
	if err := c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&info.Synchronous); err != nil {
		return info, err
	}
	if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&info.JournalMode); err != nil {
		return info, err
	}
	if err := c.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&info.AutoCheckpoint); err != nil {
		return info, err
	}
	if info.JournalMode != "wal" {
		return info, fmt.Errorf("journal_mode=%s, want wal", info.JournalMode)
	}
	if err := c.Raw(func(dc any) error {
		return registerHooks(dc, int32(info.AutoCheckpoint))
	}); err != nil {
		return info, err
	}
	var busy, logN, ckpt int
	if err := c.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logN, &ckpt); err != nil {
		return info, err
	}
	if busy != 0 || logN != ckpt {
		return info, fmt.Errorf("baseline checkpoint busy=%d log=%d checkpointed=%d", busy, logN, ckpt)
	}
	return info, nil
}

func registerHooks(driverConn any, threshold int32) error {
	v := reflect.ValueOf(driverConn)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return fmt.Errorf("driver conn %T", driverConn)
	}
	elem := v.Elem()
	dbField := elem.FieldByName("db")
	tlsField := elem.FieldByName("tls")
	if !dbField.IsValid() || !tlsField.IsValid() {
		return fmt.Errorf("sqlite conn fields missing on %T", driverConn)
	}
	db := uintptr(dbField.Uint())
	tls := (*libc.TLS)(unsafe.Pointer(tlsField.Pointer()))
	if db == 0 || tls == nil {
		return fmt.Errorf("nil sqlite connection")
	}
	sqlite3.Xsqlite3_wal_hook(tls, db, cFuncPtr(walHook), uintptr(threshold))
	writePathMu.Lock()
	writePathLast[db] = 0
	writePathMu.Unlock()

	hooker, ok := driverConn.(sqlite.HookRegisterer)
	if !ok {
		return fmt.Errorf("conn %T is not a commit-hook registerer", driverConn)
	}
	hooker.RegisterCommitHook(func() int32 {
		writePathCommits.Add(1)
		return 0
	})
	return nil
}
