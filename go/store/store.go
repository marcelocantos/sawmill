// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package store provides SQLite-backed persistence for codebase metadata
// including file records, symbol indices, recipes, and conventions.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // SQLite driver registration.
)

// SymbolRecord is a single symbol record stored in the database.
type SymbolRecord struct {
	ID        int64 // populated by read queries; ignored on insert
	Name      string
	Kind      string
	FilePath  string
	StartLine int
	StartCol  int
	EndLine   int
	EndCol    int
	StartByte int
	EndByte   int

	// Signature is the first line of the declaration's source. Used for the
	// discovery FTS index; not stored in the symbols table itself.
	Signature string

	// Doc is the leading line-comment block above the declaration, with the
	// comment prefix stripped. Used for the discovery FTS index.
	Doc string

	// Evidence is a lowercased, space-padded token bag (" tok1 tok2 ")
	// derived from the symbol's identifier, path, doc/comment text, and
	// in-body literals. Used by find_by_concept (which matches against the
	// full body span, unlike the FTS index which only covers name +
	// signature + leading doc). Empty for callers that don't compute it.
	Evidence string
}

// SearchHit is one ranked result from SearchCode.
type SearchHit struct {
	SymbolRecord
	Score float64 // bm25 score; lower is better
}

// EdgeRecord is one outgoing reference to record in the symbol_refs table.
// Source resolution (which function contains the edge) happens inside
// UpdateRefs by byte containment, so callers don't supply it.
type EdgeRecord struct {
	Kind      string // "call" | "type_use" | "import_use"
	DstName   string
	StartByte int
	EndByte   int
	StartLine int
	StartCol  int
}

// GraphEdge is one row from a graph_expand traversal — a directed edge with
// resolved endpoints.
type GraphEdge struct {
	Kind      string
	SrcName   string // empty if the edge originates outside any function
	SrcKind   string
	SrcFile   string
	DstName   string
	DstKind   string // empty if unresolved
	DstFile   string // empty if unresolved
	StartLine int
	StartCol  int
}

// Recipe is a saved transformation recipe.
type Recipe struct {
	Name        string
	Description string
	Params      []string
	Steps       json.RawMessage
}

// Convention is a saved convention check.
type Convention struct {
	Name         string
	Description  string
	CheckProgram string
}

// Store is a SQLite-backed persistence layer for codebase metadata.
type Store struct {
	db    *sql.DB
	ranks rankCache
	// abortAfterFile is a test seam. IndexFile calls it after the file row
	// is written and before symbols. A non-nil error rolls that transaction
	// back. Production leaves it nil.
	abortAfterFile func() error
}

// sqlExec is the subset of *sql.DB and *sql.Tx that the file index writes use.
type sqlExec interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	Prepare(query string) (*sql.Stmt, error)
}

// Apply connection-local settings on every new or replacement connection.
const storePragmas = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=cache_size(-16000)&_pragma=mmap_size(268435456)"

// Open opens or creates the store at the given path.
func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: storePragmas}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("opening store at %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// OpenInMemory opens an in-memory store (for testing).
func OpenInMemory() (*Store, error) {
	db, err := sql.Open("sqlite", ":memory:?"+storePragmas)
	if err != nil {
		return nil, fmt.Errorf("opening in-memory store: %w", err)
	}
	db.SetMaxOpenConns(1) // Each :memory: connection has a separate database.
	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	s.ranks.stop()
	<-s.ranks.done
	return s.db.Close()
}

func (s *Store) init() error {
	_, err := s.db.Exec(`
		PRAGMA journal_mode=WAL;

		CREATE TABLE IF NOT EXISTS project_root (path TEXT PRIMARY KEY);

		CREATE TABLE IF NOT EXISTS files (
			path TEXT PRIMARY KEY,
			language TEXT NOT NULL,
			mtime_secs INTEGER NOT NULL,
			mtime_nanos INTEGER NOT NULL,
			content_hash TEXT NOT NULL
		);`)
	if err != nil {
		return fmt.Errorf("initialising store schema: %w", err)
	}

	// Migrations: add columns introduced after the initial schema.
	have, err := s.fileColumns()
	if err != nil {
		return err
	}
	if !have["source"] {
		if _, err := s.db.Exec("ALTER TABLE files ADD COLUMN source BLOB"); err != nil {
			return fmt.Errorf("adding source column: %w", err)
		}
	}
	if !have["scope"] {
		if _, err := s.db.Exec(`ALTER TABLE files ADD COLUMN scope TEXT NOT NULL DEFAULT 'owned'`); err != nil {
			return fmt.Errorf("adding scope column: %w", err)
		}
	}

	// symbols.importance (🎯T38.3) and symbols.evidence (find_by_concept) are
	// added by the CREATE TABLE below for new schemas; these ALTERs migrate
	// existing ones. columns() returns empty when the table doesn't exist yet
	// (fresh DB), so the len guard skips the ALTER and lets CREATE TABLE do it.
	haveSym, err := s.columns("symbols")
	if err != nil {
		return err
	}
	if len(haveSym) > 0 && !haveSym["importance"] {
		if _, err := s.db.Exec(`ALTER TABLE symbols ADD COLUMN importance REAL NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("adding importance column: %w", err)
		}
	}
	if len(haveSym) > 0 && !haveSym["evidence"] {
		if _, err := s.db.Exec(`ALTER TABLE symbols ADD COLUMN evidence TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("adding evidence column: %w", err)
		}
	}

	_, err = s.db.Exec(`

		CREATE TABLE IF NOT EXISTS symbols (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			kind TEXT NOT NULL,
			file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
			start_line INTEGER NOT NULL,
			start_col INTEGER NOT NULL,
			end_line INTEGER NOT NULL,
			end_col INTEGER NOT NULL,
			start_byte INTEGER NOT NULL,
			end_byte INTEGER NOT NULL,
			importance REAL NOT NULL DEFAULT 0,
			evidence TEXT NOT NULL DEFAULT ''
		);

		CREATE INDEX IF NOT EXISTS idx_symbols_name ON symbols(name);
		CREATE INDEX IF NOT EXISTS idx_symbols_file ON symbols(file_path);
		CREATE INDEX IF NOT EXISTS idx_symbols_kind ON symbols(kind);
		CREATE INDEX IF NOT EXISTS idx_symbols_importance ON symbols(importance DESC);

		CREATE INDEX IF NOT EXISTS idx_files_language ON files(language);

		CREATE TABLE IF NOT EXISTS recipes (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			params_json TEXT NOT NULL,
			steps_json TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS conventions (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			check_program TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS invariants (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			rule_json TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS equivalences (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			left_pattern TEXT NOT NULL,
			right_pattern TEXT NOT NULL,
			preferred_direction TEXT NOT NULL DEFAULT ''
		);

		CREATE TABLE IF NOT EXISTS fixes (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			diagnostic_regex TEXT NOT NULL,
			action_json TEXT NOT NULL,
			confidence TEXT NOT NULL DEFAULT 'suggest'
		);

		CREATE TABLE IF NOT EXISTS concepts (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			aliases_json TEXT NOT NULL DEFAULT '[]'
		);

		CREATE VIRTUAL TABLE IF NOT EXISTS symbols_fts USING fts5(
			name,
			signature,
			doc,
			kind      UNINDEXED,
			file_path UNINDEXED,
			tokenize = 'unicode61 remove_diacritics 2',
			prefix   = '2 3 4 5 6'
		);

		CREATE TABLE IF NOT EXISTS symbol_refs (
			id            INTEGER PRIMARY KEY,
			src_symbol_id INTEGER REFERENCES symbols(id) ON DELETE CASCADE,
			src_file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
			dst_name      TEXT NOT NULL,
			kind          TEXT NOT NULL,
			start_byte    INTEGER NOT NULL,
			end_byte      INTEGER NOT NULL,
			start_line    INTEGER NOT NULL,
			start_col     INTEGER NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_refs_src       ON symbol_refs(src_symbol_id, kind);
		CREATE INDEX IF NOT EXISTS idx_refs_dst_name  ON symbol_refs(dst_name, kind);
		CREATE INDEX IF NOT EXISTS idx_refs_file      ON symbol_refs(src_file_path);

		CREATE TABLE IF NOT EXISTS symbol_vecs (
			symbol_id INTEGER PRIMARY KEY REFERENCES symbols(id) ON DELETE CASCADE,
			vec       BLOB NOT NULL,
			body_hash TEXT NOT NULL,
			model_id  TEXT NOT NULL,
			dim       INTEGER NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_symbol_vecs_model ON symbol_vecs(model_id);

		-- 🎯T40: LLM-distilled per-symbol summaries.
		CREATE TABLE IF NOT EXISTS symbol_summaries (
			symbol_id    INTEGER PRIMARY KEY REFERENCES symbols(id) ON DELETE CASCADE,
			summary      TEXT NOT NULL,
			prompt_id    TEXT NOT NULL,
			model_id     TEXT NOT NULL DEFAULT '',
			cost_usd     REAL NOT NULL DEFAULT 0,
			tokens       INTEGER NOT NULL DEFAULT 0,
			generated_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_summaries_prompt ON symbol_summaries(prompt_id);

		-- 🎯T40: LLM-extracted typed knowledge-graph edges (distinct from the
		-- syntactic symbol_refs table — these come from a model and carry
		-- confidence + prompt_id provenance).
		CREATE TABLE IF NOT EXISTS kg_edges (
			id            INTEGER PRIMARY KEY,
			src_symbol_id INTEGER NOT NULL REFERENCES symbols(id) ON DELETE CASCADE,
			dst_name      TEXT NOT NULL,
			kind          TEXT NOT NULL,
			confidence    REAL NOT NULL DEFAULT 0,
			prompt_id     TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_kg_src      ON kg_edges(src_symbol_id, kind);
		CREATE INDEX IF NOT EXISTS idx_kg_dst_name ON kg_edges(dst_name, kind);

		-- 🎯T40: typed failure log so we don't silently drop summarisation
		-- attempts that fail (parse errors, API errors, cost-cap aborts).
		CREATE TABLE IF NOT EXISTS summary_failures (
			id           INTEGER PRIMARY KEY,
			symbol_id    INTEGER REFERENCES symbols(id) ON DELETE CASCADE,
			prompt_id    TEXT NOT NULL,
			reason       TEXT NOT NULL,
			occurred_at  INTEGER NOT NULL,
			retry_count  INTEGER NOT NULL DEFAULT 0
		);
		CREATE INDEX IF NOT EXISTS idx_summary_failures_sym ON summary_failures(symbol_id);

		-- 🎯T40: vectors for LLM-distilled summaries. Mirrors symbol_vecs but
		-- keyed independently so a symbol can carry both a body embedding
		-- (semantic search over identifiers / signatures / leading docs) and
		-- a summary embedding (semantic search over the model summary). The
		-- retriever fires distinct provenance values when each contributes.
		CREATE TABLE IF NOT EXISTS symbol_summary_vecs (
			symbol_id INTEGER PRIMARY KEY REFERENCES symbols(id) ON DELETE CASCADE,
			vec       BLOB NOT NULL,
			body_hash TEXT NOT NULL,
			model_id  TEXT NOT NULL,
			dim       INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_summary_vecs_model ON symbol_summary_vecs(model_id);
	`)
	if err != nil {
		return fmt.Errorf("initialising store schema: %w", err)
	}
	if err := s.ensureFileFTSCleanup(); err != nil {
		return fmt.Errorf("migrating file deletion to clean up FTS: %w", err)
	}
	s.ranks.ctx, s.ranks.stop = context.WithCancel(context.Background())
	s.ranks.changed = make(chan struct{}, 1)
	s.ranks.done = make(chan struct{})
	go s.rankLoop()
	return nil
}

// FTS5 cannot participate in foreign-key cascades. Install the trigger
// and remove orphaned rows left by older versions in the same transaction.
func (s *Store) ensureFileFTSCleanup() error {
	var installed bool
	err := s.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type = 'trigger' AND name = 'remove_file_fts'
	)`).Scan(&installed)
	if err != nil || installed {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`
		CREATE TRIGGER IF NOT EXISTS remove_file_fts BEFORE DELETE ON files
		BEGIN
			DELETE FROM symbols_fts
			WHERE rowid IN (SELECT id FROM symbols WHERE file_path = OLD.path);
		END;
		DELETE FROM symbols_fts
		WHERE rowid NOT IN (SELECT id FROM symbols);
	`); err != nil {
		return err
	}
	return tx.Commit()
}

// splitMtime splits a time.Time into (unix_secs, nanos) for storage.
func splitMtime(t time.Time) (int64, int64) {
	return t.Unix(), int64(t.Nanosecond())
}

// fileColumns returns the set of column names currently on the files table.
func (s *Store) fileColumns() (map[string]bool, error) {
	return s.columns("files")
}

// columns returns the set of column names on the named table, or an empty
// map if the table does not exist yet.
func (s *Store) columns(table string) (map[string]bool, error) {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("checking %s schema: %w", table, err)
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scanning table_info(%s): %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// RecordRoot preserves the identity of empty projects for cache expiry.
// Older stores can only recover it from a tracked file.
func (s *Store) RecordRoot(path string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO project_root(path) VALUES (?)", path)
	return err
}

// --- Files ---

// CheckFile checks if a file is cached and up-to-date. Returns the stored
// content hash if cached and current, empty string if stale/missing.
func (s *Store) CheckFile(path string, mtime time.Time) (string, error) {
	secs, nanos := splitMtime(mtime)
	var hash string
	err := s.db.QueryRow(
		"SELECT content_hash FROM files WHERE path = ? AND mtime_secs = ? AND mtime_nanos = ?",
		path, secs, nanos,
	).Scan(&hash)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("checking file %s: %w", path, err)
	}
	return hash, nil
}

// UpsertFile records a parsed file's metadata and source bytes. scope is one
// of "owned", "library", or "ignored" (use scope.Kind.String()). For library
// scope, callers should pass nil source — it will be re-read from disk via
// the FileAccessor on demand.
func (s *Store) UpsertFile(path, language string, mtime time.Time, contentHash string, source []byte, scope string) error {
	return upsertFile(s.db, path, language, mtime, contentHash, source, scope)
}

func upsertFile(ex sqlExec, path, language string, mtime time.Time, contentHash string, source []byte, scope string) error {
	if scope == "" {
		scope = "owned"
	}
	secs, nanos := splitMtime(mtime)
	_, err := ex.Exec(
		`INSERT INTO files (path, language, mtime_secs, mtime_nanos, content_hash, source, scope)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(path) DO UPDATE SET
			language = excluded.language,
			mtime_secs = excluded.mtime_secs,
			mtime_nanos = excluded.mtime_nanos,
			content_hash = excluded.content_hash,
			source = excluded.source,
			scope = excluded.scope`,
		path, language, secs, nanos, contentHash, source, scope,
	)
	if err != nil {
		return fmt.Errorf("upserting file %s: %w", path, err)
	}
	return nil
}

// TestingAbortAfterFile installs a hook for tests. IndexFile calls it after
// the file row is written and before symbols; a non-nil error rolls the
// file transaction back. Pass nil to clear the hook.
func (s *Store) TestingAbortAfterFile(fn func() error) {
	s.abortAfterFile = fn
}

// IndexFile writes the file row, its symbols, the FTS rows, and its refs in
// one transaction. A crash before commit leaves none of them.
func (s *Store) IndexFile(path, language string, mtime time.Time, contentHash string, source []byte, scope string, symbols []SymbolRecord, edges []EdgeRecord) error {
	defer s.graphChanged()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning file index: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if err := upsertFile(tx, path, language, mtime, contentHash, source, scope); err != nil {
		return err
	}
	if s.abortAfterFile != nil {
		if err := s.abortAfterFile(); err != nil {
			return err
		}
	}
	if err := writeSymbols(tx, path, symbols); err != nil {
		return err
	}
	if err := writeRefs(tx, path, edges); err != nil {
		return err
	}
	return tx.Commit()
}

// FileScope returns the stored scope for a file ("owned", "library", or
// "ignored"). Returns "" if the file is not tracked.
func (s *Store) FileScope(path string) (string, error) {
	var scope string
	err := s.db.QueryRow("SELECT scope FROM files WHERE path = ?", path).Scan(&scope)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading scope for %s: %w", path, err)
	}
	return scope, nil
}

// ReadSource returns the stored source bytes for a file. For library-scope
// files (where source is intentionally not cached), the bytes are re-read
// from disk on demand.
func (s *Store) ReadSource(path string) ([]byte, error) {
	var source []byte
	var scope string
	err := s.db.QueryRow("SELECT source, scope FROM files WHERE path = ?", path).Scan(&source, &scope)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("file %s not found in store", path)
	}
	if err != nil {
		return nil, fmt.Errorf("reading source for %s: %w", path, err)
	}
	if source != nil {
		return source, nil
	}
	// Library-scope (or legacy) row with no cached source — read from disk.
	disk, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading library source %s from disk: %w", path, err)
	}
	return disk, nil
}

// FileLanguage returns the stored language extension for a file.
func (s *Store) FileLanguage(path string) (string, error) {
	var lang string
	err := s.db.QueryRow("SELECT language FROM files WHERE path = ?", path).Scan(&lang)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("file %s not found in store", path)
	}
	if err != nil {
		return "", fmt.Errorf("reading language for %s: %w", path, err)
	}
	return lang, nil
}

// LanguageSummary returns a map of language -> file count from the store.
func (s *Store) LanguageSummary() (map[string]int, error) {
	rows, err := s.db.Query("SELECT language, COUNT(*) FROM files GROUP BY language")
	if err != nil {
		return nil, fmt.Errorf("querying language summary: %w", err)
	}
	defer rows.Close()
	summary := make(map[string]int)
	for rows.Next() {
		var lang string
		var count int
		if err := rows.Scan(&lang, &count); err != nil {
			return nil, fmt.Errorf("scanning language summary: %w", err)
		}
		summary[lang] = count
	}
	return summary, rows.Err()
}

// FileCount returns the total number of tracked files.
func (s *Store) FileCount() (int, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM files").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting files: %w", err)
	}
	return count, nil
}

// RemoveFile removes a file and its symbols (via ON DELETE CASCADE).
func (s *Store) RemoveFile(path string) error {
	defer s.graphChanged()
	_, err := s.db.Exec("DELETE FROM files WHERE path = ?", path)
	if err != nil {
		return fmt.Errorf("removing file %s: %w", path, err)
	}
	return nil
}

// TrackedFiles lists all tracked file paths.
func (s *Store) TrackedFiles() ([]string, error) {
	rows, err := s.db.Query("SELECT path FROM files ORDER BY path")
	if err != nil {
		return nil, fmt.Errorf("listing tracked files: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("reading tracked file path: %w", err)
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// TrackedFileRecord is the metadata for a tracked file, without source bytes.
type TrackedFileRecord struct {
	Path        string
	Language    string
	ContentHash string
}

// TrackedMtimes returns the recorded modification time of every tracked file.
func (s *Store) TrackedMtimes() (map[string]time.Time, error) {
	rows, err := s.db.Query("SELECT path, mtime_secs, mtime_nanos FROM files")
	if err != nil {
		return nil, fmt.Errorf("listing tracked mtimes: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var path string
		var secs, nanos int64
		if err := rows.Scan(&path, &secs, &nanos); err != nil {
			return nil, fmt.Errorf("scanning tracked mtime: %w", err)
		}
		out[path] = time.Unix(secs, nanos)
	}
	return out, rows.Err()
}

// TrackedFilesWithMeta returns metadata for all tracked files.
func (s *Store) TrackedFilesWithMeta() ([]TrackedFileRecord, error) {
	rows, err := s.db.Query("SELECT path, language, content_hash FROM files ORDER BY path")
	if err != nil {
		return nil, fmt.Errorf("listing tracked files: %w", err)
	}
	defer rows.Close()

	var records []TrackedFileRecord
	for rows.Next() {
		var r TrackedFileRecord
		if err := rows.Scan(&r.Path, &r.Language, &r.ContentHash); err != nil {
			return nil, fmt.Errorf("scanning tracked file: %w", err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// --- Symbols ---

// UpdateSymbols clears and re-inserts symbols for a file, keeping the FTS
// index in sync. The FTS rowid is aligned with symbols.id so search results
// can be joined back to symbol rows cheaply.
func (s *Store) UpdateSymbols(filePath string, symbols []SymbolRecord) error {
	defer s.graphChanged()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := writeSymbols(tx, filePath, symbols); err != nil {
		return err
	}
	return tx.Commit()
}

func writeSymbols(ex sqlExec, filePath string, symbols []SymbolRecord) error {
	// Delete FTS rows for this file's symbols BEFORE the symbols themselves —
	// the symbols.id values are needed to identify the matching FTS rowids.
	if _, err := ex.Exec(
		`DELETE FROM symbols_fts WHERE rowid IN (SELECT id FROM symbols WHERE file_path = ?)`,
		filePath,
	); err != nil {
		return fmt.Errorf("clearing FTS for %s: %w", filePath, err)
	}
	if _, err := ex.Exec("DELETE FROM symbols WHERE file_path = ?", filePath); err != nil {
		return fmt.Errorf("clearing symbols for %s: %w", filePath, err)
	}

	insertSym, err := ex.Prepare(
		`INSERT INTO symbols
		 (name, kind, file_path, start_line, start_col, end_line, end_col, start_byte, end_byte, evidence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("preparing symbol insert: %w", err)
	}
	defer insertSym.Close()

	insertFTS, err := ex.Prepare(
		`INSERT INTO symbols_fts (rowid, name, signature, doc, kind, file_path)
		 VALUES (?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("preparing FTS insert: %w", err)
	}
	defer insertFTS.Close()

	for _, sym := range symbols {
		res, err := insertSym.Exec(
			sym.Name, sym.Kind, filePath,
			sym.StartLine, sym.StartCol, sym.EndLine, sym.EndCol,
			sym.StartByte, sym.EndByte, sym.Evidence,
		)
		if err != nil {
			return fmt.Errorf("inserting symbol %q for %s: %w", sym.Name, filePath, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("reading last insert id: %w", err)
		}
		if _, err := insertFTS.Exec(
			id,
			splitIdentifier(sym.Name),
			sym.Signature,
			sym.Doc,
			sym.Kind,
			filePath,
		); err != nil {
			return fmt.Errorf("inserting FTS row for %q in %s: %w", sym.Name, filePath, err)
		}
	}
	return nil
}

// UpdateRefs clears and re-inserts the outgoing references for filePath.
// src_symbol_id is computed by smallest-byte-containment against the file's
// function and method symbols; edges originating outside any function (e.g.
// top-level imports) carry a NULL src_symbol_id.
func (s *Store) UpdateRefs(filePath string, edges []EdgeRecord) error {
	defer s.graphChanged()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning ref transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := writeRefs(tx, filePath, edges); err != nil {
		return err
	}
	return tx.Commit()
}

func writeRefs(ex sqlExec, filePath string, edges []EdgeRecord) error {
	if _, err := ex.Exec(`DELETE FROM symbol_refs WHERE src_file_path = ?`, filePath); err != nil {
		return fmt.Errorf("clearing refs for %s: %w", filePath, err)
	}

	if len(edges) == 0 {
		return nil
	}

	// Load enclosing-candidate symbols once per file. Sorted by extent ASC so
	// the smallest enclosing match wins.
	type container struct {
		id        int64
		startByte int
		endByte   int
	}
	rows, err := ex.Query(
		`SELECT id, start_byte, end_byte
		   FROM symbols
		  WHERE file_path = ? AND kind IN ('function','method')
		  ORDER BY (end_byte - start_byte) ASC`,
		filePath,
	)
	if err != nil {
		return fmt.Errorf("loading containers for %s: %w", filePath, err)
	}
	var containers []container
	for rows.Next() {
		var c container
		if err := rows.Scan(&c.id, &c.startByte, &c.endByte); err != nil {
			rows.Close()
			return fmt.Errorf("scanning container: %w", err)
		}
		containers = append(containers, c)
	}
	rows.Close()

	stmt, err := ex.Prepare(`INSERT INTO symbol_refs
		(src_symbol_id, src_file_path, dst_name, kind, start_byte, end_byte, start_line, start_col)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("preparing ref insert: %w", err)
	}
	defer stmt.Close()

	for _, e := range edges {
		var srcID sql.NullInt64
		for _, c := range containers {
			if c.startByte <= e.StartByte && e.EndByte <= c.endByte {
				srcID = sql.NullInt64{Int64: c.id, Valid: true}
				break
			}
		}
		if _, err := stmt.Exec(
			srcID, filePath, e.DstName, e.Kind,
			e.StartByte, e.EndByte, e.StartLine, e.StartCol,
		); err != nil {
			return fmt.Errorf("inserting ref (%s -> %s) for %s: %w", e.Kind, e.DstName, filePath, err)
		}
	}
	return nil
}

// ExpandForward returns the edges leaving any symbol that matches the given
// name (and optionally kind). Destination symbols are resolved by name-join
// at query time; unresolved edges still appear with empty DstFile / DstKind.
func (s *Store) ExpandForward(srcName, srcKind string, edgeKind string) ([]GraphEdge, error) {
	q := strings.Builder{}
	q.WriteString(`
		SELECT
		  COALESCE(src.name, ''), COALESCE(src.kind, ''), r.src_file_path,
		  r.kind, r.dst_name,
		  COALESCE(dst.kind, ''), COALESCE(dst.file_path, ''),
		  r.start_line, r.start_col
		FROM symbol_refs r
		LEFT JOIN symbols src ON src.id = r.src_symbol_id
		LEFT JOIN symbols dst
		       ON dst.name = r.dst_name
		      AND dst.kind IN ('function','method','type')
		WHERE src.name = ?`)
	args := []any{srcName}
	if srcKind != "" {
		q.WriteString(" AND src.kind = ?")
		args = append(args, srcKind)
	}
	if edgeKind != "" {
		q.WriteString(" AND r.kind = ?")
		args = append(args, edgeKind)
	}
	q.WriteString(" ORDER BY r.id")
	return scanGraphEdges(s.db, q.String(), args)
}

// ExpandReverse returns edges pointing AT a symbol with the given name (and
// optionally kind). This is the "who references X" direction.
func (s *Store) ExpandReverse(dstName, dstKind string, edgeKind string) ([]GraphEdge, error) {
	q := strings.Builder{}
	q.WriteString(`
		SELECT
		  COALESCE(src.name, ''), COALESCE(src.kind, ''), r.src_file_path,
		  r.kind, r.dst_name,
		  COALESCE(dst.kind, ''), COALESCE(dst.file_path, ''),
		  r.start_line, r.start_col
		FROM symbol_refs r
		LEFT JOIN symbols src ON src.id = r.src_symbol_id
		LEFT JOIN symbols dst
		       ON dst.name = r.dst_name
		      AND dst.kind IN ('function','method','type')
		WHERE r.dst_name = ?`)
	args := []any{dstName}
	if dstKind != "" {
		q.WriteString(" AND (dst.kind = ? OR dst.kind IS NULL)")
		args = append(args, dstKind)
	}
	if edgeKind != "" {
		q.WriteString(" AND r.kind = ?")
		args = append(args, edgeKind)
	}
	q.WriteString(" ORDER BY r.id")
	return scanGraphEdges(s.db, q.String(), args)
}

func scanGraphEdges(db *sql.DB, query string, args []any) ([]GraphEdge, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("graph expand: %w", err)
	}
	defer rows.Close()
	var out []GraphEdge
	for rows.Next() {
		var e GraphEdge
		if err := rows.Scan(
			&e.SrcName, &e.SrcKind, &e.SrcFile,
			&e.Kind, &e.DstName,
			&e.DstKind, &e.DstFile,
			&e.StartLine, &e.StartCol,
		); err != nil {
			return nil, fmt.Errorf("scanning graph edge: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SearchCode runs a full-text search over the discovery index and returns
// ranked hits. query is an FTS5 MATCH expression — callers may pass a plain
// word list ("parse connection") or use FTS5 operators directly. kind, if
// non-empty, restricts results to that symbol kind. pathGlob, if non-empty,
// restricts by SQL GLOB on file_path. limit caps the number of returned hits;
// pass <=0 for an internal default.
func (s *Store) SearchCode(query, kind, pathGlob string, limit int) ([]SearchHit, error) {
	if limit <= 0 {
		limit = 50
	}
	key := s.pinRanks()
	defer rankQueries.Delete(key)
	q := strings.Builder{}
	// Combined ranking: BM25 (lower is better) minus a small importance
	// premium (higher is better), so PageRank only matters as a tie-breaker
	// among similarly-scored FTS hits.
	const importanceWeight = 0.5
	q.WriteString(`
		SELECT s.id, s.name, s.kind, s.file_path,
		       s.start_line, s.start_col, s.end_line, s.end_col,
		       s.start_byte, s.end_byte,
		       fts.signature, fts.doc,
		       bm25(symbols_fts) - ? * sawmill_rank(?, s.id) AS rank
		  FROM symbols_fts fts
		  JOIN symbols s ON s.id = fts.rowid
		 WHERE symbols_fts MATCH ?`)
	args := []any{importanceWeight, key, expandFTSQuery(query)}
	if kind != "" {
		q.WriteString(" AND s.kind = ?")
		args = append(args, kind)
	}
	if pathGlob != "" {
		q.WriteString(" AND s.file_path GLOB ?")
		args = append(args, pathGlob)
	}
	q.WriteString(" ORDER BY rank ASC LIMIT ?")
	args = append(args, limit)

	rows, err := s.db.Query(q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search_code (%q): %w", query, err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var (
			hit    SearchHit
			rec    SymbolRecord
			sig    sql.NullString
			doc    sql.NullString
			scoreD sql.NullFloat64
		)
		if err := rows.Scan(
			&rec.ID, &rec.Name, &rec.Kind, &rec.FilePath,
			&rec.StartLine, &rec.StartCol, &rec.EndLine, &rec.EndCol,
			&rec.StartByte, &rec.EndByte,
			&sig, &doc, &scoreD,
		); err != nil {
			return nil, fmt.Errorf("scanning search hit: %w", err)
		}
		rec.Signature = sig.String
		rec.Doc = doc.String
		hit.SymbolRecord = rec
		hit.Score = scoreD.Float64
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// FindSymbolsInScopes is FindSymbols restricted to files whose scope is in
// the given set. An empty set means no scope filter.
func (s *Store) FindSymbolsInScopes(name, kind string, scopes []string) ([]SymbolRecord, error) {
	if len(scopes) == 0 {
		return s.FindSymbols(name, kind)
	}

	var queryName string
	var useLike bool
	if prefix, ok := strings.CutSuffix(name, "*"); ok {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix)
		queryName = escaped + "%"
		useLike = true
	} else {
		queryName = name
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(scopes)), ",")
	args := []any{queryName}
	if kind != "" {
		args = append(args, kind)
	}
	for _, sc := range scopes {
		args = append(args, sc)
	}

	nameOp := "= ?"
	if useLike {
		nameOp = `LIKE ? ESCAPE '\'`
	}
	kindClause := ""
	if kind != "" {
		kindClause = " AND s.kind = ?"
	}

	q := fmt.Sprintf(`
		SELECT s.name, s.kind, s.file_path, s.start_line, s.start_col, s.end_line, s.end_col,
		       s.start_byte, s.end_byte
		  FROM symbols s
		  JOIN files   f ON f.path = s.file_path
		 WHERE s.name %s%s
		   AND f.scope IN (%s)`, nameOp, kindClause, placeholders)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("finding scoped symbols %q: %w", name, err)
	}
	defer rows.Close()
	return scanSymbolRows(rows)
}

// FindSymbols finds symbols by name (exact or prefix match if name ends with
// '*') and optional kind filter.
func (s *Store) FindSymbols(name string, kind string) ([]SymbolRecord, error) {
	var queryName string
	var useLike bool

	if prefix, ok := strings.CutSuffix(name, "*"); ok {
		// Escape LIKE special chars, then append %.
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix)
		queryName = escaped + "%"
		useLike = true
	} else {
		queryName = name
	}

	var sqlStr string
	var args []any

	if useLike {
		if kind != "" {
			sqlStr = `SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
					  start_byte, end_byte FROM symbols WHERE name LIKE ? ESCAPE '\' AND kind = ?`
			args = []any{queryName, kind}
		} else {
			sqlStr = `SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
					  start_byte, end_byte FROM symbols WHERE name LIKE ? ESCAPE '\'`
			args = []any{queryName}
		}
	} else {
		if kind != "" {
			// Without statistics SQLite chooses the low-selectivity kind index
			// and reads every function for a single exact-name lookup.
			sqlStr = `SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
                      start_byte, end_byte FROM symbols INDEXED BY idx_symbols_name
                      WHERE name = ? AND kind = ?`
			args = []any{queryName, kind}
		} else {
			sqlStr = `SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
					  start_byte, end_byte FROM symbols WHERE name = ?`
			args = []any{queryName}
		}
	}

	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("finding symbols %q: %w", name, err)
	}
	defer rows.Close()

	return scanSymbolRows(rows)
}

// SymbolByID looks up one symbol by primary key. Returns (record, true) on
// hit, or (zero, false) if no row matches.
func (s *Store) SymbolByID(id int64) (SymbolRecord, bool) {
	var rec SymbolRecord
	row := s.db.QueryRow(
		`SELECT id, name, kind, file_path, start_line, start_col, end_line, end_col, start_byte, end_byte
		   FROM symbols WHERE id = ?`, id)
	if err := row.Scan(&rec.ID, &rec.Name, &rec.Kind, &rec.FilePath,
		&rec.StartLine, &rec.StartCol, &rec.EndLine, &rec.EndCol,
		&rec.StartByte, &rec.EndByte); err != nil {
		return rec, false
	}
	return rec, true
}

// SymbolIDsByName returns up to `limit` symbol ids matching name. Optional
// kind filter restricts further. Used by graph expansion when only the name
// is known.
func (s *Store) SymbolIDsByName(name, kind string, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 8
	}
	var (
		rows *sql.Rows
		err  error
	)
	if kind == "" {
		rows, err = s.db.Query(
			`SELECT id FROM symbols WHERE name = ? LIMIT ?`, name, limit)
	} else {
		rows, err = s.db.Query(
			`SELECT id FROM symbols WHERE name = ? AND kind = ? LIMIT ?`, name, kind, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SymbolsInFile returns all symbols in a file.
func (s *Store) SymbolsInFile(path string) ([]SymbolRecord, error) {
	rows, err := s.db.Query(
		`SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
		 start_byte, end_byte FROM symbols WHERE file_path = ?`,
		path,
	)
	if err != nil {
		return nil, fmt.Errorf("listing symbols in %s: %w", path, err)
	}
	defer rows.Close()

	return scanSymbolRows(rows)
}

func scanSymbolRows(rows *sql.Rows) ([]SymbolRecord, error) {
	var records []SymbolRecord
	for rows.Next() {
		var r SymbolRecord
		if err := rows.Scan(
			&r.Name, &r.Kind, &r.FilePath,
			&r.StartLine, &r.StartCol, &r.EndLine, &r.EndCol,
			&r.StartByte, &r.EndByte,
		); err != nil {
			return nil, fmt.Errorf("scanning symbol row: %w", err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// --- Recipes ---

// SaveRecipe saves or updates a recipe.
func (s *Store) SaveRecipe(name, description string, params []string, steps json.RawMessage) error {
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("serialising recipe params: %w", err)
	}

	_, err = s.db.Exec(
		`INSERT INTO recipes (name, description, params_json, steps_json)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			description = excluded.description,
			params_json = excluded.params_json,
			steps_json = excluded.steps_json`,
		name, description, string(paramsJSON), string(steps),
	)
	if err != nil {
		return fmt.Errorf("saving recipe %q: %w", name, err)
	}
	return nil
}

// LoadRecipe loads a recipe by name. Returns nil if not found.
func (s *Store) LoadRecipe(name string) (*Recipe, error) {
	var paramsJSON, stepsJSON, description string
	err := s.db.QueryRow(
		"SELECT params_json, steps_json, description FROM recipes WHERE name = ?",
		name,
	).Scan(&paramsJSON, &stepsJSON, &description)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading recipe %q: %w", name, err)
	}

	var params []string
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		return nil, fmt.Errorf("deserialising recipe params: %w", err)
	}

	return &Recipe{
		Name:        name,
		Description: description,
		Params:      params,
		Steps:       json.RawMessage(stepsJSON),
	}, nil
}

// ListRecipes returns all recipe names with descriptions.
func (s *Store) ListRecipes() ([]Recipe, error) {
	rows, err := s.db.Query("SELECT name, description FROM recipes ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("listing recipes: %w", err)
	}
	defer rows.Close()

	var recipes []Recipe
	for rows.Next() {
		var r Recipe
		if err := rows.Scan(&r.Name, &r.Description); err != nil {
			return nil, fmt.Errorf("reading recipe row: %w", err)
		}
		recipes = append(recipes, r)
	}
	return recipes, rows.Err()
}

// DeleteRecipe deletes a recipe. Returns true if a recipe was deleted.
func (s *Store) DeleteRecipe(name string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM recipes WHERE name = ?", name)
	if err != nil {
		return false, fmt.Errorf("deleting recipe %q: %w", name, err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// --- Conventions ---

// SaveConvention saves or updates a convention.
func (s *Store) SaveConvention(name, description, checkProgram string) error {
	_, err := s.db.Exec(
		`INSERT INTO conventions (name, description, check_program)
		 VALUES (?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			description = excluded.description,
			check_program = excluded.check_program`,
		name, description, checkProgram,
	)
	if err != nil {
		return fmt.Errorf("saving convention %q: %w", name, err)
	}
	return nil
}

// ListConventions returns all conventions.
func (s *Store) ListConventions() ([]Convention, error) {
	rows, err := s.db.Query("SELECT name, description, check_program FROM conventions ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("listing conventions: %w", err)
	}
	defer rows.Close()

	var conventions []Convention
	for rows.Next() {
		var c Convention
		if err := rows.Scan(&c.Name, &c.Description, &c.CheckProgram); err != nil {
			return nil, fmt.Errorf("reading convention row: %w", err)
		}
		conventions = append(conventions, c)
	}
	return conventions, rows.Err()
}

// DeleteConvention deletes a convention. Returns true if one was deleted.
func (s *Store) DeleteConvention(name string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM conventions WHERE name = ?", name)
	if err != nil {
		return false, fmt.Errorf("deleting convention %q: %w", name, err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// --- Invariants ---

// Invariant is a saved structural invariant check.
type Invariant struct {
	Name        string
	Description string
	RuleJSON    string
}

// SaveInvariant saves or updates an invariant.
func (s *Store) SaveInvariant(name, description, ruleJSON string) error {
	_, err := s.db.Exec(
		`INSERT INTO invariants (name, description, rule_json)
		 VALUES (?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			description = excluded.description,
			rule_json = excluded.rule_json`,
		name, description, ruleJSON,
	)
	if err != nil {
		return fmt.Errorf("saving invariant %q: %w", name, err)
	}
	return nil
}

// ListInvariants returns all invariants.
func (s *Store) ListInvariants() ([]Invariant, error) {
	rows, err := s.db.Query("SELECT name, description, rule_json FROM invariants ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("listing invariants: %w", err)
	}
	defer rows.Close()

	var invariants []Invariant
	for rows.Next() {
		var inv Invariant
		if err := rows.Scan(&inv.Name, &inv.Description, &inv.RuleJSON); err != nil {
			return nil, fmt.Errorf("reading invariant row: %w", err)
		}
		invariants = append(invariants, inv)
	}
	return invariants, rows.Err()
}

// DeleteInvariant deletes an invariant. Returns true if one was deleted.
func (s *Store) DeleteInvariant(name string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM invariants WHERE name = ?", name)
	if err != nil {
		return false, fmt.Errorf("deleting invariant %q: %w", name, err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// LoadInvariant loads an invariant by name. Returns nil if not found.
func (s *Store) LoadInvariant(name string) (*Invariant, error) {
	var inv Invariant
	err := s.db.QueryRow(
		"SELECT name, description, rule_json FROM invariants WHERE name = ?",
		name,
	).Scan(&inv.Name, &inv.Description, &inv.RuleJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading invariant %q: %w", name, err)
	}
	return &inv, nil
}

// --- Equivalences ---

// EquivalenceDirection enumerates the legal preferred-direction values for
// an equivalence. The empty string means no direction is preferred (both
// forms are equally acceptable).
const (
	EquivalenceDirectionNone  = ""
	EquivalenceDirectionLeft  = "left"
	EquivalenceDirectionRight = "right"
)

// Equivalence is a saved bidirectional code-pattern pair. The patterns use
// the same $placeholder DSL as migrate_type. PreferredDirection is
// EquivalenceDirectionLeft if the left pattern is preferred,
// EquivalenceDirectionRight if the right is preferred, or "" if neither.
type Equivalence struct {
	Name               string
	Description        string
	LeftPattern        string
	RightPattern       string
	PreferredDirection string
}

// SaveEquivalence saves or updates an equivalence pair.
func (s *Store) SaveEquivalence(name, description, leftPattern, rightPattern, preferredDirection string) error {
	switch preferredDirection {
	case EquivalenceDirectionNone, EquivalenceDirectionLeft, EquivalenceDirectionRight:
	default:
		return fmt.Errorf("invalid preferred_direction %q (want %q, %q, or empty)",
			preferredDirection, EquivalenceDirectionLeft, EquivalenceDirectionRight)
	}
	_, err := s.db.Exec(
		`INSERT INTO equivalences (name, description, left_pattern, right_pattern, preferred_direction)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			description = excluded.description,
			left_pattern = excluded.left_pattern,
			right_pattern = excluded.right_pattern,
			preferred_direction = excluded.preferred_direction`,
		name, description, leftPattern, rightPattern, preferredDirection,
	)
	if err != nil {
		return fmt.Errorf("saving equivalence %q: %w", name, err)
	}
	return nil
}

// ListEquivalences returns all equivalences, ordered by name.
func (s *Store) ListEquivalences() ([]Equivalence, error) {
	rows, err := s.db.Query(
		"SELECT name, description, left_pattern, right_pattern, preferred_direction FROM equivalences ORDER BY name",
	)
	if err != nil {
		return nil, fmt.Errorf("listing equivalences: %w", err)
	}
	defer rows.Close()

	var equivs []Equivalence
	for rows.Next() {
		var e Equivalence
		if err := rows.Scan(&e.Name, &e.Description, &e.LeftPattern, &e.RightPattern, &e.PreferredDirection); err != nil {
			return nil, fmt.Errorf("reading equivalence row: %w", err)
		}
		equivs = append(equivs, e)
	}
	return equivs, rows.Err()
}

// LoadEquivalence loads an equivalence by name. Returns nil if not found.
func (s *Store) LoadEquivalence(name string) (*Equivalence, error) {
	var e Equivalence
	err := s.db.QueryRow(
		"SELECT name, description, left_pattern, right_pattern, preferred_direction FROM equivalences WHERE name = ?",
		name,
	).Scan(&e.Name, &e.Description, &e.LeftPattern, &e.RightPattern, &e.PreferredDirection)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading equivalence %q: %w", name, err)
	}
	return &e, nil
}

// DeleteEquivalence deletes an equivalence. Returns true if one was deleted.
func (s *Store) DeleteEquivalence(name string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM equivalences WHERE name = ?", name)
	if err != nil {
		return false, fmt.Errorf("deleting equivalence %q: %w", name, err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// --- Fixes ---

// FixConfidence values control whether auto_fix applies a matched fix
// automatically or only suggests it.
const (
	FixConfidenceAuto    = "auto"
	FixConfidenceSuggest = "suggest"
)

// Fix is a saved diagnostic-pattern → fix-action mapping. The diagnostic
// regex matches against an LSP diagnostic message; named captures from the
// regex are bound and made available to the action (a recipe reference with
// parameter bindings or an inline transform spec, encoded as JSON).
type Fix struct {
	Name            string
	Description     string
	DiagnosticRegex string
	ActionJSON      string
	Confidence      string // "auto" or "suggest"
}

// SaveFix saves or updates a fix entry. Returns an error if confidence is
// not one of the legal values.
func (s *Store) SaveFix(name, description, diagnosticRegex, actionJSON, confidence string) error {
	switch confidence {
	case FixConfidenceAuto, FixConfidenceSuggest:
	case "":
		confidence = FixConfidenceSuggest
	default:
		return fmt.Errorf("invalid confidence %q (want %q or %q)",
			confidence, FixConfidenceAuto, FixConfidenceSuggest)
	}
	_, err := s.db.Exec(
		`INSERT INTO fixes (name, description, diagnostic_regex, action_json, confidence)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			description = excluded.description,
			diagnostic_regex = excluded.diagnostic_regex,
			action_json = excluded.action_json,
			confidence = excluded.confidence`,
		name, description, diagnosticRegex, actionJSON, confidence,
	)
	if err != nil {
		return fmt.Errorf("saving fix %q: %w", name, err)
	}
	return nil
}

// ListFixes returns all fix entries, ordered by name.
func (s *Store) ListFixes() ([]Fix, error) {
	rows, err := s.db.Query(
		"SELECT name, description, diagnostic_regex, action_json, confidence FROM fixes ORDER BY name",
	)
	if err != nil {
		return nil, fmt.Errorf("listing fixes: %w", err)
	}
	defer rows.Close()

	var fixes []Fix
	for rows.Next() {
		var f Fix
		if err := rows.Scan(&f.Name, &f.Description, &f.DiagnosticRegex, &f.ActionJSON, &f.Confidence); err != nil {
			return nil, fmt.Errorf("reading fix row: %w", err)
		}
		fixes = append(fixes, f)
	}
	return fixes, rows.Err()
}

// LoadFix loads a fix by name. Returns nil if not found.
func (s *Store) LoadFix(name string) (*Fix, error) {
	var f Fix
	err := s.db.QueryRow(
		"SELECT name, description, diagnostic_regex, action_json, confidence FROM fixes WHERE name = ?",
		name,
	).Scan(&f.Name, &f.Description, &f.DiagnosticRegex, &f.ActionJSON, &f.Confidence)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading fix %q: %w", name, err)
	}
	return &f, nil
}

// DeleteFix deletes a fix. Returns true if one was deleted.
func (s *Store) DeleteFix(name string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM fixes WHERE name = ?", name)
	if err != nil {
		return false, fmt.Errorf("deleting fix %q: %w", name, err)
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}
