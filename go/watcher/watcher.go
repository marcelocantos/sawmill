// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package watcher watches a directory tree for file changes with debouncing.
package watcher

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/marcelocantos/sawmill/scope"
)

// ErrDescriptorBudget reports that watching a tree would take the process past
// its descriptor budget.
var ErrDescriptorBudget = errors.New("watching would exceed the descriptor budget")

// EventKind describes the type of file system change.
type EventKind int

const (
	Created  EventKind = iota
	Modified           // file content changed
	Removed            // file deleted or renamed away
)

// FileEvent represents a single debounced file system change.
type FileEvent struct {
	Path string
	Kind EventKind
}

// debounceDuration is the window within which duplicate events for the same
// path are collapsed into one.
const debounceDuration = 100 * time.Millisecond

// Watcher watches a directory tree for file changes.
type Watcher struct {
	backend *watchBackend
	done    chan struct{}
	// root is the absolute directory this watcher is confined to, left
	// unresolved so paths match the classifier's own root.
	root string
	// rootResolved is root with symlinks resolved. Containment compares
	// resolved paths, while the walk stays on the unresolved root so paths
	// line up with the classifier, whose root is unresolved too. Conflating
	// the two made every path look outside the classifier's root, which
	// silently reclassified node_modules as owned.
	rootResolved string
	closed       sync.Once
	classifier   *scope.Classifier
	// stopped is closed when run returns.
	stopped  chan struct{}
	mu       sync.Mutex
	failure  error
	closeErr error
}

// Watch starts watching root and its non-ignored, non-library subdirectories.
// classifier must not be nil.
//
// Two properties are load-bearing, both learned from a daemon that ended up
// watching /Applications and / itself:
//
//   - Nothing outside root is ever watched. Directory symlinks are not
//     followed. Each backend keeps the watched paths beneath root.
//   - Library directories (node_modules, vendor, …) are indexed but not
//     watched. On macOS, kqueue costs one file descriptor
//     per watched *file*, and dependency trees dominate the file count by an
//     order of magnitude while almost never changing under us.
//
// A tree that does not fit the descriptor budget is refused whole, with
// ErrDescriptorBudget, and nothing is left open.
//
// It returns a Watcher and a channel that receives debounced FileEvents.
// The caller must call Close when done to release resources.
func Watch(root string, classifier *scope.Classifier) (*Watcher, <-chan FileEvent, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, nil, err
	}

	// A project path can have symlinked parents (for example /var on
	// macOS), but the final component must be a real directory.
	info, err := os.Lstat(absRoot)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("watch root is not a directory: %s", absRoot)
	}
	rootResolved, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, nil, err
	}

	w := &Watcher{
		done:         make(chan struct{}),
		root:         absRoot,
		rootResolved: rootResolved,
		classifier:   classifier,
		stopped:      make(chan struct{}),
	}
	w.backend, err = startBackend(w)
	if err != nil {
		return nil, nil, err
	}

	events := make(chan FileEvent, 64)
	go w.run(events)

	return w, events, nil
}

// Close stops the watcher and closes the events channel.
func (w *Watcher) Close() error {
	w.closed.Do(func() { close(w.done) })
	<-w.stopped
	return w.closeErr
}

// Failure reports why a running watcher stopped providing coverage.
func (w *Watcher) Failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure
}

func (w *Watcher) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failure = err
	log.Printf("sawmill: ERROR: not watching %s: %v; queries refresh from disk", w.root, err)
}

type watchBackend struct {
	events <-chan fsnotify.Event
	errors <-chan error
	close  func() error
	// update extends or removes directory watches on inotify and other
	// backends that report directory changes themselves.
	update func(fsnotify.Event) (skip bool, err error)
}

type pendingEvent struct {
	kind     EventKind
	deadline time.Time
}

type debounceWindow map[string]pendingEvent

func (window debounceWindow) add(path string, kind EventKind, now time.Time) {
	if existing, ok := window[path]; ok {
		kind = existing.kind
	}
	window[path] = pendingEvent{kind: kind, deadline: now.Add(debounceDuration)}
}

// flush publishes due events and returns the next deadline, if any.
func (window debounceWindow) flush(now time.Time, emit func(FileEvent) bool) time.Time {
	var next time.Time
	for path, ev := range window {
		if !ev.deadline.After(now) {
			if !emit(FileEvent{Path: path, Kind: ev.kind}) {
				return time.Time{}
			}
			delete(window, path)
		} else if next.IsZero() || ev.deadline.Before(next) {
			next = ev.deadline
		}
	}
	return next
}

// run is the background goroutine that debounces events and forwards them.
func (w *Watcher) run(out chan<- FileEvent) {
	defer close(w.stopped)
	defer close(out)
	defer func() {
		w.closeErr = w.backend.close()
		if w.closeErr != nil {
			log.Printf("sawmill: closing watcher for %s: %v", w.root, w.closeErr)
		}
	}()

	pending := make(debounceWindow)
	timer := time.NewTimer(time.Hour) // will be reset below
	timer.Stop()
	defer timer.Stop()

	for {
		select {
		case <-w.done:
			return

		case ev, ok := <-w.backend.events:
			if !ok {
				// The native backend publishes its terminal error before
				// closing its event channel.
				if err, ok := <-w.backend.errors; ok {
					w.fail(err)
				} else {
					w.fail(errors.New("watch backend stopped"))
				}
				return
			}
			if w.backend.update != nil {
				skip, err := w.backend.update(ev)
				if err != nil {
					w.fail(err)
					return
				}
				if skip {
					continue
				}
			}

			var kind EventKind
			switch {
			case ev.Has(fsnotify.Create):
				kind = Created
			case ev.Has(fsnotify.Write):
				kind = Modified
			case ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename):
				kind = Removed
			default:
				// Attribute events can come from merely reading a file.
				// Content changes arrive as Write.
				continue
			}

			if !w.isRelevant(ev.Name) {
				continue
			}

			wasEmpty := len(pending) == 0
			pending.add(ev.Name, kind, time.Now())
			if wasEmpty {
				timer.Reset(time.Until(pending[ev.Name].deadline))
			}

		case <-timer.C:
			next := pending.flush(time.Now(), func(event FileEvent) bool {
				select {
				case out <- event:
					return true
				case <-w.done:
					return false
				}
			})
			if !next.IsZero() {
				timer.Reset(time.Until(next))
			}

		case err, ok := <-w.backend.errors:
			if !ok {
				err = errors.New("watch backend stopped")
			}
			w.fail(err)
			return
		}
	}
}

// contains reports whether path is root itself or lies beneath it. Paths are
// compared after symlink resolution, so a symlink pointing out of the tree is
// rejected on where it leads rather than where it sits.
//
// A path that cannot be resolved (it was deleted between the event and this
// check, most likely) is rejected: refusing to watch something that may be
// outside the root is always the safe direction.
func (w *Watcher) contains(path string) bool {
	if w.rootResolved == "" {
		return true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if resolved == w.rootResolved {
		return true
	}
	rel, err := filepath.Rel(w.rootResolved, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// shouldWatchDir reports whether a directory belongs in the watch set.
// Ignored directories are skipped outright; library directories are indexed
// but deliberately not watched (see Watch).
func (w *Watcher) shouldWatchDir(path string) bool {
	if w.classifier == nil {
		return true
	}
	switch w.classifier.Classify(path, true) {
	case scope.Ignored, scope.Library:
		return false
	}
	return true
}

// isRelevant reports whether a file change should be forwarded. Hidden files,
// files in ignored directories, and symlinks are dropped.
//
// Symlinks are dropped so neither the watcher nor the index follows them.
// A path that no longer exists is still eligible for a removal event.
func (w *Watcher) isRelevant(path string) bool {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return w.relevantName(path)
}

func (w *Watcher) relevantName(path string) bool {
	if w.classifier != nil && w.classifier.Classify(path, false) == scope.Ignored {
		return false
	}
	if strings.HasPrefix(filepath.Base(path), ".") {
		return false
	}
	return true
}
