// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// PageRank parameters. Defaults are tuned to converge quickly on the kinds
// of small/medium codebases Sawmill indexes; raising iterations beyond ~50
// adds cost without meaningfully changing ranks.
const (
	pageRankDamping    = 0.85
	pageRankIterations = 50
	pageRankTolerance  = 1e-6
)

// edgeKindWeights weights different reference kinds when computing
// importance. Calls weighted highest — they capture runtime dependency, the
// strongest "X is important to Y" signal. Type-uses are close behind. Import
// edges are intentionally damped because every file in the module typically
// imports the same handful of utility modules, which would otherwise drown
// out real centrality.
var edgeKindWeights = map[string]float64{
	"call":       1.0,
	"type_use":   0.7,
	"import_use": 0.2,
}

type rankMap map[int64]float64

type rankCache struct {
	current    atomic.Pointer[rankMap]
	compute    sync.Mutex // only refreshes serialize, never readers or indexers
	dirtySince atomic.Pointer[time.Time]
	retryAfter atomic.Pointer[time.Time]
	changed    chan struct{}
	ctx        context.Context
	stop       context.CancelFunc
	done       chan struct{}
}

// Each SQL statement pins one immutable snapshot, including across a swap.
// Pass a query ID, never a Go pointer, through the SQLite driver.
var rankQueries sync.Map
var nextRankQuery atomic.Int64

func init() {
	err := sqlite.RegisterScalarFunction("sawmill_rank", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		snapshot, ok := rankQueries.Load(args[0])
		id, valid := args[1].(int64)
		if !ok || !valid {
			return float64(0), nil
		}
		return snapshot.(rankMap)[id], nil
	})
	if err != nil {
		panic(err)
	}
}

func (s *Store) pinRanks() int64 {
	key := nextRankQuery.Add(1)
	if snapshot := s.ranks.current.Load(); snapshot != nil {
		rankQueries.Store(key, *snapshot)
	}
	return key
}

// ScheduleImportance queues a refresh even after a warm load with no
// changed files. Scores live in memory, so a reopened store needs a pass.
func (s *Store) ScheduleImportance() { s.graphChanged() }

func (s *Store) graphChanged() {
	if s.ranks.dirtySince.Load() == nil {
		now := time.Now()
		s.ranks.dirtySince.CompareAndSwap(nil, &now)
	}
	select {
	case s.ranks.changed <- struct{}{}:
	default:
	}
}

const (
	rankMaxDelay = 30 * time.Second
	rankQuiet    = 2 * time.Second
	rankInterval = 10 * time.Second
	rankRetry    = time.Minute
)

func (s *Store) rankLoop() {
	defer close(s.ranks.done)
	var timer *time.Timer
	var tick <-chan time.Time
	var earliest time.Time
	for {
		select {
		case <-s.ranks.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.ranks.changed:
			since := s.ranks.dirtySince.Load()
			if since == nil {
				continue
			}
			// Further edits may move the quiet deadline, never the burst deadline.
			delay := max(min(rankQuiet, time.Until(since.Add(rankMaxDelay))), time.Until(earliest))
			if retry := s.ranks.retryAfter.Load(); retry != nil {
				delay = max(delay, time.Until(*retry))
			}
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			tick = timer.C
		case <-tick:
			tick = nil
			if retry := s.ranks.retryAfter.Load(); retry != nil && time.Until(*retry) > 0 {
				timer.Reset(time.Until(*retry))
				tick = timer.C
				continue
			}
			if s.ranks.dirtySince.Load() == nil {
				continue
			}
			earliest = time.Now().Add(rankInterval)
			if err := s.RecomputeImportance(); err != nil && s.ranks.ctx.Err() == nil {
				log.Printf("sawmill: keeping previous ranks after refresh failed: %v; retry in %s", err, rankRetry)
			}
		}
	}
}

// RecomputeImportance takes a consistent WAL snapshot, releases the connection
// before PageRank iteration and publishes the result in a single pointer swap.
func (s *Store) RecomputeImportance() (err error) {
	s.ranks.compute.Lock()
	defer s.ranks.compute.Unlock()
	// Edits during the scan start the next burst and cannot be lost.
	s.ranks.dirtySince.Store(nil)
	defer func() {
		if err != nil {
			retry := time.Now().Add(rankRetry)
			s.ranks.retryAfter.Store(&retry)
			s.graphChanged()
		} else {
			s.ranks.retryAfter.Store(nil)
		}
	}()
	ctx := s.ranks.ctx
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Step 1: load all resolved edges (both src and dst resolved to symbol ids).
	// Unresolved edges are excluded — they have no meaningful PageRank
	// contribution because the destination doesn't exist as a known symbol.
	rows, err := tx.QueryContext(ctx, `
		SELECT r.src_symbol_id, dst.id, r.kind
		FROM symbol_refs r
		JOIN symbols dst
		  ON dst.name = r.dst_name
		 AND dst.kind IN ('function','method','type')
		WHERE r.src_symbol_id IS NOT NULL
	`)
	if err != nil {
		return fmt.Errorf("loading resolved edges: %w", err)
	}
	type weightedEdge struct {
		dst    int64
		weight float64
	}
	outAdj := make(map[int64][]weightedEdge)
	totalWeight := make(map[int64]float64) // per-source weight sum
	nodes := make(map[int64]bool)
	for rows.Next() {
		var src, dst int64
		var kind string
		if err := rows.Scan(&src, &dst, &kind); err != nil {
			rows.Close()
			return fmt.Errorf("scanning edge: %w", err)
		}
		w := edgeKindWeights[kind]
		if w == 0 {
			w = 1.0 // unknown kind: default weight
		}
		outAdj[src] = append(outAdj[src], weightedEdge{dst: dst, weight: w})
		totalWeight[src] += w
		nodes[src] = true
		nodes[dst] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading edges: %w", err)
	}

	// Step 2: include all symbols as nodes (even ones with no edges) so the
	// distribution sums to 1 and dangling nodes are handled correctly.
	allRows, err := tx.QueryContext(ctx, "SELECT id FROM symbols")
	if err != nil {
		return fmt.Errorf("loading symbol ids: %w", err)
	}
	for allRows.Next() {
		var id int64
		if err := allRows.Scan(&id); err != nil {
			allRows.Close()
			return fmt.Errorf("scanning symbol id: %w", err)
		}
		nodes[id] = true
	}
	allRows.Close()
	if err := allRows.Err(); err != nil {
		return fmt.Errorf("reading symbols: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(nodes) == 0 {
		s.ranks.current.Store(nil)
		return nil
	}
	// Step 3: run PageRank.
	n := float64(len(nodes))
	base := (1 - pageRankDamping) / n
	rank := make(rankMap, len(nodes))
	for v := range nodes {
		rank[v] = 1.0 / n
	}
	next := make(rankMap, len(nodes))

	for iter := 0; iter < pageRankIterations; iter++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var dangling float64
		for v := range nodes {
			next[v] = base
			if _, hasOut := outAdj[v]; !hasOut {
				dangling += rank[v]
			}
		}
		// Distribute dangling rank uniformly across all nodes.
		if dangling > 0 {
			share := pageRankDamping * dangling / n
			for v := range nodes {
				next[v] += share
			}
		}
		// Distribute weighted out-edges.
		for u, es := range outAdj {
			tw := totalWeight[u]
			if tw == 0 {
				continue
			}
			share := pageRankDamping * rank[u] / tw
			for _, e := range es {
				next[e.dst] += share * e.weight
			}
		}
		// Convergence check.
		var diff float64
		for v, r := range rank {
			diff += math.Abs(next[v] - r)
		}
		rank, next = next, rank
		if diff < pageRankTolerance {
			break
		}
	}

	s.ranks.current.Store(&rank)
	return nil
}

// CentralSymbol is one row from CentralSymbols — a symbol record plus its
// computed importance score.
type CentralSymbol struct {
	SymbolRecord
	Importance float64
}

// CentralSymbols returns the top-N symbols by importance, optionally
// restricted by SQL GLOB path filter and kind filter.
func (s *Store) CentralSymbols(pathGlob, kind string, limit int) ([]CentralSymbol, error) {
	if limit <= 0 {
		limit = 50
	}
	key := s.pinRanks()
	defer rankQueries.Delete(key)
	q := `SELECT name, kind, file_path, start_line, start_col, end_line, end_col,
              start_byte, end_byte, sawmill_rank(?, id) AS score
       FROM symbols
       WHERE score > 0`
	args := []any{key}
	if kind != "" {
		q += " AND kind = ?"
		args = append(args, kind)
	}
	if pathGlob != "" {
		q += " AND file_path GLOB ?"
		args = append(args, pathGlob)
	}
	q += " ORDER BY score DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("central_symbols: %w", err)
	}
	defer rows.Close()
	var out []CentralSymbol
	for rows.Next() {
		var c CentralSymbol
		var imp sql.NullFloat64
		if err := rows.Scan(
			&c.Name, &c.Kind, &c.FilePath,
			&c.StartLine, &c.StartCol, &c.EndLine, &c.EndCol,
			&c.StartByte, &c.EndByte, &imp,
		); err != nil {
			return nil, fmt.Errorf("scanning central symbol: %w", err)
		}
		c.Importance = imp.Float64
		out = append(out, c)
	}
	return out, rows.Err()
}
