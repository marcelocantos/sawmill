// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package modelpool manages a shared, reference-counted pool of
// CodebaseModels keyed by project root. Multiple MCP sessions targeting the
// same root share one model (amortised parsing). Models are evicted after an
// idle period when no sessions reference them.
package modelpool

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/marcelocantos/sawmill/model"
)

const idleEvictionTimeout = 5 * time.Minute

type entry struct {
	model *model.CodebaseModel
	refs  int
	timer *time.Timer
}

// Pool ref-counts CodebaseModels by project root. Get/Release pair off; the
// model is closed after idleEvictionTimeout with no active borrowers.
type Pool struct {
	mu      sync.Mutex
	entries map[string]*entry
}

// New creates an empty pool.
func New() *Pool {
	return &Pool{entries: make(map[string]*entry)}
}

// Get returns the model for root, loading it lazily on first access.
// Increments the reference count. Callers must call Release when done.
func (p *Pool) Get(root string) (*model.CodebaseModel, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.entries == nil {
		return nil, errors.New("model pool is closed")
	}
	if e, ok := p.entries[root]; ok {
		e.refs++
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
		return e.model, nil
	}

	m, err := model.Load(root)
	if err != nil {
		return nil, err
	}
	p.entries[root] = &entry{model: m, refs: 1}
	return m, nil
}

// Release decrements the reference count for root. When it reaches zero, an
// idle timer starts; if no new borrower arrives before it fires, the model
// is closed and removed from the pool. A Release when refs is already zero
// does not move refs below zero and does not arm another timer.
func (p *Pool) Release(root string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e, ok := p.entries[root]
	if !ok || e.refs <= 0 {
		return
	}
	e.refs--
	if e.refs == 0 {
		e.timer = time.AfterFunc(idleEvictionTimeout, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if e, ok := p.entries[root]; ok && e.refs <= 0 {
				log.Printf("evicting idle model for %s", root)
				e.model.Close()
				delete(p.entries, root)
			}
		})
	}
}

// Unwatched describes pooled models without live filesystem coverage.
func (p *Pool) Unwatched() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var roots []string
	for root, e := range p.entries {
		if err := e.model.WatchFailure(); err != nil {
			roots = append(roots, fmt.Sprintf("%s: %v", root, err))
		}
	}
	slices.Sort(roots)
	return roots
}

// CloseAll closes every model in the pool immediately.
func (p *Pool) CloseAll() {
	p.mu.Lock()
	entries := p.entries
	p.entries = nil
	p.mu.Unlock()
	// launchd gives the entire daemon ten seconds. A slow root must not
	// keep other models from cancelling rank scans and closing their WALs.
	var closing sync.WaitGroup
	for root, e := range entries {
		if e.timer != nil {
			e.timer.Stop()
		}
		closing.Go(func() {
			if err := e.model.Close(); err != nil {
				log.Printf("sawmill: closing %s: %v", root, err)
			}
		})
	}
	closing.Wait()
}
