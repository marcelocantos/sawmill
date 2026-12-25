// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package watcher_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/sawmill/fdusage"
	"github.com/marcelocantos/sawmill/scope"
	"github.com/marcelocantos/sawmill/watcher"
)

// buildTree writes owned source files at the root and libFiles files under
// node_modules, and returns the root.
func buildTree(t *testing.T, owned, libFiles int) string {
	t.Helper()
	root := t.TempDir()
	for i := range owned {
		p := filepath.Join(root, fmt.Sprintf("owned%d.go", i))
		if err := os.WriteFile(p, []byte("package main\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	lib := filepath.Join(root, "node_modules", "pkg")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for i := range libFiles {
		p := filepath.Join(lib, fmt.Sprintf("dep%d.js", i))
		if err := os.WriteFile(p, []byte("module.exports = 1\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	return root
}

// watchCost reports how many descriptors a watcher on this tree costs.
func watchCost(t *testing.T, root string) int {
	t.Helper()
	before, err := fdusage.Count()
	if err != nil {
		t.Skipf("descriptor counting unavailable: %v", err)
	}
	w, _, err := watcher.Watch(root, newTestClassifier(t, root))
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	during, err := fdusage.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	w.Close()
	return during - before
}

// TestWatchCostIsIndependentOfDependencyTreeSize is the descriptor-budget
// oracle.
//
// On macOS the kqueue backend opens one descriptor per watched file, so
// before library directories were excluded, watch cost scaled with total file
// count — and dependency trees are where the files are. One project model was
// measured holding 25,620 descriptors, so an ordinary working set reached the
// per-process ceiling on its own.
//
// Tenfold more dependency files must not cost meaningfully more descriptors.
// The assertion is on the shape of the curve rather than an absolute number,
// which keeps it honest across machines and Go versions.
func TestWatchCostIsIndependentOfDependencyTreeSize(t *testing.T) {
	small := watchCost(t, buildTree(t, 5, 50))
	large := watchCost(t, buildTree(t, 5, 500))

	t.Logf("watch cost: %d descriptors with 50 dependency files, %d with 500", small, large)

	// A tenfold increase in dependency files would previously have cost
	// roughly tenfold more descriptors. Allow generous slack for runtime
	// noise while still failing loudly if the scaling ever returns.
	if large > small+50 {
		t.Errorf("watch cost grew from %d to %d when dependency files went 50 -> 500; "+
			"library directories appear to be watched again", small, large)
	}
}

// TestWatchCostStaysWithinBudget checks the reading the daemon logs against
// the same limit that the wedged daemon exceeded.
func TestWatchCostStaysWithinBudget(t *testing.T) {
	root := buildTree(t, 20, 500)

	w, _, err := watcher.Watch(root, newTestClassifier(t, root))
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	defer w.Close()

	u, err := fdusage.Read()
	if err != nil {
		t.Skipf("descriptor reading unavailable: %v", err)
	}
	t.Logf("descriptor usage while watching: %s", u)

	if u.Limit == 0 {
		t.Fatal("Limit() = 0; the budget check would be vacuous")
	}
	if u.OverBudget() {
		t.Errorf("usage %s is over the %.0f%% budget for a single small tree", u, fdusage.Budget*100)
	}
}

// Move a prebuilt batch in one rename at a time, without ever lowering the
// hard limit. The watcher must give up before it consumes recovery headroom.
func TestWatchGrowthLeavesDescriptorsForRecovery(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("kqueue uses one descriptor per file")
	}
	root, incoming := t.TempDir(), t.TempDir()
	var files []string
	for i := range 140 {
		name := fmt.Sprintf("source%d.go", i)
		if err := os.WriteFile(filepath.Join(incoming, name), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, name)
	}
	classifier := newTestClassifier(t, root)
	before, err := fdusage.Count()
	if err != nil {
		t.Fatal(err)
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	testLimit := limit
	testLimit.Cur = uint64(before + 80)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &testLimit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			t.Error(err)
		}
	})
	w, events, err := watcher.Watch(root, classifier)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, name := range files {
		if err := os.Rename(filepath.Join(incoming, name), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	timeout := time.After(eventTimeout)
	for {
		select {
		case _, ok := <-events:
			if ok {
				continue
			}
			if err := w.Failure(); !errors.Is(err, watcher.ErrDescriptorBudget) {
				t.Fatalf("expected visible budget failure, got %v", err)
			}
			after, err := fdusage.Count()
			if err != nil || after > before+4 {
				t.Fatalf("fallback must release its watches: before=%d after=%d err=%v", before, after, err)
			}
			return
		case <-timeout:
			n, err := fdusage.Count()
			t.Fatalf("watcher kept running after the growth exceeded its budget: count=%d err=%v", n, err)
		}
	}
}

func TestWatchReclaimsMovedSubtree(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("kqueue uses one descriptor per file")
	}
	root := t.TempDir()
	oldDir, newDir := filepath.Join(root, "old"), filepath.Join(root, "new")
	if err := os.MkdirAll(filepath.Join(oldDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		path := filepath.Join(oldDir, "sub", fmt.Sprintf("a%d.go", i))
		if err := os.WriteFile(path, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, events, err := watcher.Watch(root, newTestClassifier(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	before, err := fdusage.Count()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(newDir, "sub", "a0.go")
	// Leave at least a full debounce window between writes. Continuously
	// rewriting the marker can postpone the very event we are waiting for.
	probe := time.NewTicker(eventTimeout / 5)
	defer probe.Stop()
	deadline := time.After(eventTimeout)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("watcher stopped after an in-budget directory move")
			}
			if ev.Path == marker {
				after, err := fdusage.Count()
				if err != nil || after > before+4 {
					t.Fatalf("move retained old subtree descriptors: before=%d after=%d err=%v", before, after, err)
				}
				return
			}
		case <-probe.C:
			if err := os.WriteFile(marker, []byte("package p\nfunc AfterMove() {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		case <-deadline:
			t.Fatal("watcher did not observe files at the new path")
		}
	}
}

func TestConcurrentWatchesShareBudgetAndCountSubdirectoriesOnce(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("kqueue uses one descriptor per file")
	}
	type result struct {
		w   *watcher.Watcher
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	type tree struct {
		root       string
		classifier *scope.Classifier
	}
	var trees []tree
	for range 2 {
		root := t.TempDir()
		for i := range 21 {
			dir := filepath.Join(root, fmt.Sprintf("directory%d", i))
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "file.go"), []byte("package p\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		trees = append(trees, tree{root, newTestClassifier(t, root)})
	}

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	before, err := fdusage.Count()
	if err != nil {
		t.Fatal(err)
	}
	limit := old
	// 46 descriptors fit (43 vnodes and 3 queue/pipe descriptors);
	// counting the 21 subdirectories a second time does not.
	limit.Cur = uint64(before+52) * 4 / 3
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
			t.Error(err)
		}
	}()

	for _, tree := range trees {
		go func() {
			<-start
			w, _, err := watcher.Watch(tree.root, tree.classifier)
			results <- result{w, err}
		}()
	}
	close(start)
	watched := 0
	for range trees {
		r := <-results
		if r.err == nil {
			watched++
			defer r.w.Close()
		} else if !errors.Is(r.err, watcher.ErrDescriptorBudget) {
			t.Error(r.err)
		}
	}
	if watched != 1 {
		t.Fatalf("%d concurrent trees admitted, want exactly one", watched)
	}
}
