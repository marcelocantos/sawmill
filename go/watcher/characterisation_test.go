// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package watcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/scope"
)

// insideDebounce separates two filesystem operations so kqueue delivers both.
// A row with two gaps (three operations) has to stay inside one
// debounceDuration window, so the gap is a quarter of that window.
const insideDebounce = debounceDuration / 4

// TestCharacterisationKindPairs is the watcher half of the state-machines
// ratchet (docs/lenses/state-machines.md). Each row is one (first kind, later
// kind) pair. The flushed kind is a literal: today's loop keeps the first
// kind (watcher.go, the pending map).
//
// A path cannot be created twice without a removal in between, or removed
// twice without a create in between, so four rows drive the named pair with
// that intervening kind in the same window. The flush is still the first kind.
func TestCharacterisationKindPairs(t *testing.T) {
	type row struct {
		first string
		later string
		want  EventKind
		prep  bool
		ops   []kindOp
	}
	rows := []row{
		{first: "Created", later: "Modified", want: Created, ops: []kindOp{opCreate, opModify}},
		{first: "Created", later: "Removed", want: Created, ops: []kindOp{opCreate, opRemove}},
		// Remove between the two creates: the path has to disappear before it can be created again.
		{first: "Created", later: "Created", want: Created, ops: []kindOp{opCreate, opRemove, opCreate}},
		{first: "Modified", later: "Modified", want: Modified, prep: true, ops: []kindOp{opModify, opModify}},
		{first: "Modified", later: "Removed", want: Modified, prep: true, ops: []kindOp{opModify, opRemove}},
		// Remove between the modify and the later create.
		{first: "Modified", later: "Created", want: Modified, prep: true, ops: []kindOp{opModify, opRemove, opCreate}},
		{first: "Removed", later: "Created", want: Removed, prep: true, ops: []kindOp{opRemove, opCreate}},
		// Create between the removal and the later modify.
		{first: "Removed", later: "Modified", want: Removed, prep: true, ops: []kindOp{opRemove, opCreate, opModify}},
		// Create between the two removals.
		{first: "Removed", later: "Removed", want: Removed, prep: true, ops: []kindOp{opRemove, opCreate, opRemove}},
	}

	for _, row := range rows {
		t.Run(row.first+" then "+row.later, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.go")
			if row.prep {
				if err := os.WriteFile(path, []byte("package a\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			classifier, err := scope.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			w, events, err := Watch(dir, classifier)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()

			// Prove the loop is reading before the pair. A create and remove
			// issued before the first kevent read are invisible: dirChange
			// lists the directory after the file is already gone.
			warm := filepath.Join(dir, "warm.go")
			if err := os.WriteFile(warm, []byte("package warm\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if !waitForPath(events, warm, 2*time.Second) {
				t.Fatal("watcher produced no event for the warmup file")
			}

			for i, op := range row.ops {
				if i > 0 {
					time.Sleep(insideDebounce)
				}
				if err := op(path); err != nil {
					t.Fatalf("op %d: %v", i, err)
				}
			}

			// The flush is one debounce after the last event the loop recorded.
			// Under load that loop runs late, so wait for the event instead of
			// sampling the channel once. A second event inside the following
			// window means the pair was split, which is a failure.
			got := flushedKinds(events, path)
			if len(got) != 1 || got[0] != row.want {
				t.Fatalf("(first %s, later %s): flushed %s, want [%s]",
					row.first, row.later, kindList(got), kindName(row.want))
			}
		})
	}
}

type kindOp func(path string) error

func opCreate(path string) error {
	return os.WriteFile(path, []byte("package a\n"), 0o644)
}

func opModify(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString("// x\n")
	cerr := f.Close()
	if err != nil {
		return err
	}
	return cerr
}

func opRemove(path string) error {
	return os.Remove(path)
}

func waitForPath(events <-chan FileEvent, path string, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return false
			}
			if ev.Path == path {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

func flushedKinds(events <-chan FileEvent, path string) []EventKind {
	var got []EventKind
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return got
			}
			if ev.Path != path {
				continue
			}
			got = append(got, ev.Kind)
			if len(got) == 1 {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(debounceDuration + insideDebounce)
			}
		case <-timer.C:
			return got
		}
	}
}

func kindName(k EventKind) string {
	switch k {
	case Created:
		return "Created"
	case Modified:
		return "Modified"
	case Removed:
		return "Removed"
	default:
		return "unknown"
	}
}

func kindList(ks []EventKind) string {
	if len(ks) == 0 {
		return "[]"
	}
	s := "["
	for i, k := range ks {
		if i > 0 {
			s += " "
		}
		s += kindName(k)
	}
	return s + "]"
}
