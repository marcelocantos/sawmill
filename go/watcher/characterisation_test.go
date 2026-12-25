// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package watcher

import (
	"slices"
	"testing"
	"time"
)

// TestCharacterisationKindPairs is the watcher half of the state-machines
// ratchet (docs/lenses/state-machines.md). Use a controlled timeline for the
// debounce rule. Filesystem tests cover delivery from the real backend.
func TestCharacterisationKindPairs(t *testing.T) {
	rows := []struct {
		name   string
		events []EventKind
		want   EventKind
	}{
		{"Created then Modified", []EventKind{Created, Modified}, Created},
		{"Created then Removed", []EventKind{Created, Removed}, Created},
		{"Created then Created", []EventKind{Created, Removed, Created}, Created},
		{"Modified then Modified", []EventKind{Modified, Modified}, Modified},
		{"Modified then Removed", []EventKind{Modified, Removed}, Modified},
		{"Modified then Created", []EventKind{Modified, Removed, Created}, Modified},
		{"Removed then Created", []EventKind{Removed, Created}, Removed},
		{"Removed then Modified", []EventKind{Removed, Created, Modified}, Removed},
		{"Removed then Removed", []EventKind{Removed, Created, Removed}, Removed},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			const path = "a.go"
			now := time.Unix(0, 0)
			window := make(debounceWindow)
			for i, ev := range row.events {
				if i > 0 {
					now = now.Add(debounceDuration / 4)
				}
				window.add(path, ev, now)
			}
			var got []FileEvent
			emit := func(event FileEvent) bool {
				got = append(got, event)
				return true
			}
			deadline := now.Add(debounceDuration)
			if next := window.flush(deadline.Add(-time.Nanosecond), emit); next != deadline || len(got) > 0 {
				t.Fatalf("flushed too early: %v (next deadline %v, want %v)", got, next, deadline)
			}
			if next := window.flush(deadline, emit); !next.IsZero() || !slices.Equal(got, []FileEvent{{Path: path, Kind: row.want}}) {
				t.Fatalf("flushed %v, want exactly one event of kind %v", got, row.want)
			}
			if next := window.flush(deadline.Add(debounceDuration), emit); !next.IsZero() || len(got) != 1 {
				t.Fatalf("unexpected second flush: %v", got)
			}
		})
	}
}
